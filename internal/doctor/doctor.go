// Package doctor checks whether this machine can host troupe's agents. Hardware it cannot do
// without fails; software it can install later warns. Every fact comes through Host, so tests
// run it on fake system files and programs.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/secret"
)

// Level is how a requirement stands.
type Level int

const (
	OK   Level = iota
	Note       // worth knowing, never in the way
	Warn       // asks for the user's action
	Fail
)

// Line is one requirement's result: what was checked, how it stands, and what to do.
type Line struct {
	Name    string
	Level   Level
	Message string
}

// Host is where the checks read this machine.
type Host struct {
	Arch     string                                            // runtime.GOARCH
	KVM      string                                            // /dev/kvm
	Run      func(name string, args ...string) (string, error) // a program's standard output
	LookPath func(name string) (string, error)
	Units    func() error // troupe's unit is installed and current
	Retired  string       // a unit of an earlier troupe's, which the installer removes when it is still there
	Msb      string       // the msb troupe runs: a path, or a name LookPath resolves
}

// Default is this machine.
func Default(units func() error, retired string) Host {
	return Host{
		Arch: runtime.GOARCH, KVM: "/dev/kvm",
		Run: func(name string, args ...string) (string, error) {
			// Every call has a deadline: a hung program never hangs create.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, name, args...).Output()
			return string(out), err
		},
		LookPath: exec.LookPath,
		Units:    units,
		Retired:  retired,
		Msb:      msb.Program(),
	}
}

// Check runs every check, hardware first.
func Check(h Host) []Line {
	lines := []Line{arch(h), kvm(h), keys(h)}
	return append(lines, systemd(h), docker(h), microsandbox(h), sudo(h), units(h))
}

// Failed reports whether any line failed.
func Failed(lines []Line) bool {
	for _, l := range lines {
		if l.Level == Fail {
			return true
		}
	}
	return false
}

func arch(h Host) Line {
	if h.Arch != "amd64" {
		return Line{"cpu", Fail, fmt.Sprintf("this machine is %s; troupe's agents need an x86_64 (amd64) CPU", h.Arch)}
	}
	return Line{"cpu", OK, "x86_64"}
}

func kvm(h Host) Line {
	file, err := os.OpenFile(h.KVM, os.O_RDWR, 0)
	if err != nil {
		fix := "enable virtualization (VT-x) in the firmware, or on a cloud VM choose an instance with nested virtualization"
		if errors.Is(err, os.ErrPermission) {
			fix = "add your user to the kvm group (sudo usermod -aG kvm $USER), then log in again"
		}
		return Line{"kvm", Fail, fmt.Sprintf("%s is not usable (%v): %s", h.KVM, plain(err), fix)}
	}
	file.Close()
	return Line{"kvm", OK, h.KVM + " is usable"}
}

// keys is the strongest protection this machine gives agents' keys. Anything below the TPM is
// a note, never in the way: create states it and asks before it stores a key.
func keys(h Host) Line {
	tier := secret.Detect(h.Run)
	if tier == secret.TPM {
		return Line{"keys", OK, "TPM 2.0: " + tier.Describe()}
	}
	if missing := tpmLibraries(h); tier == secret.Host && missing != "" {
		return Line{"keys", Note, tier.Describe() + "; create asks before using it. This machine has a TPM 2.0, but systemd lacks its libraries (" +
			missing + "): install them (on Ubuntu, the libtss2 packages, such as libtss2-rc0t64), and keys are sealed by it"}
	}
	return Line{"keys", Note, tier.Describe() + "; create asks before using it. TPM sealing needs " + tier.Upgrade()}
}

// tpmLibraries names the libraries systemd lacks when they are all that stands between it and a
// working TPM, or is "" otherwise. Ubuntu 26.04's cloud image ships without libtss2-rc, so an EC2
// instance with NitroTPM reads as having none (2026-10-29). has-tpm2 lists each part as + or -.
func tpmLibraries(h Host) string {
	out, _ := h.Run("systemd-analyze", "has-tpm2")
	parts := strings.Fields(out)
	for _, want := range []string{"+firmware", "+driver", "+system", "+subsystem", "-libraries"} {
		if !slices.Contains(parts, want) {
			return ""
		}
	}
	var missing []string
	for _, p := range parts {
		if strings.HasPrefix(p, "-lib") && p != "-libraries" {
			missing = append(missing, strings.TrimPrefix(p, "-"))
		}
	}
	if len(missing) == 0 {
		return "unnamed"
	}
	return strings.Join(missing, ", ")
}

var firstNumber = regexp.MustCompile(`[0-9]+`)

func systemd(h Host) Line {
	out, err := h.Run("systemctl", "--version")
	version, _ := strconv.Atoi(firstNumber.FindString(out))
	if err != nil || version == 0 {
		return Line{"systemd", Warn, "systemd was not found: troupe runs each agent's VM as a systemd unit"}
	}
	// The keys line says what an older systemd, or one without systemd-creds, means for keys.
	if version < 259 {
		return Line{"systemd", Note, fmt.Sprintf("systemd %d is older than 259, the version troupe is tested on", version)}
	}
	return Line{"systemd", OK, fmt.Sprintf("systemd %d", version)}
}

func docker(h Host) Line {
	if _, err := h.Run("docker", "version", "--format", "{{.Server.Version}}"); err != nil {
		return Line{"docker", Warn, "Docker does not answer: install Docker Engine and make sure your user can run docker"}
	}
	if _, err := h.Run("docker", "buildx", "version"); err != nil {
		return Line{"docker", Warn, "Docker has no buildx: install the docker-buildx plugin"}
	}
	return Line{"docker", OK, "Docker with buildx"}
}

var msbVersion = regexp.MustCompile(`([0-9]+)\.([0-9]+)\.([0-9]+)`)

// microsandbox is msb, which runs the agents' VMs: troupe's own, downloaded by the first command
// that needs it, and its version. Whether this msb
// lets a VM reach hosts without inspecting their TLS (--tls-bypass '*', which troupe's network
// policy needs) cannot be told without a VM: create proves it in the new VM, before the agent
// starts.
func microsandbox(h Host) Line {
	path, err := h.LookPath(h.Msb)
	if err != nil {
		return Line{"msb", OK, "troupe downloads microsandbox " + msb.Version + " when it first needs it"}
	}
	out, err := h.Run(path, "--version")
	m := msbVersion.FindString(out)
	if err != nil || m == "" {
		return Line{"msb", Warn, "msb's version could not be read (" + path + " --version)"}
	}
	return Line{"msb", OK, "msb " + m + "; create checks, in the new VM, that it inspects TLS only for the hosts a key is for"}
}

func sudo(h Host) Line {
	if _, err := h.LookPath("sudo"); err != nil {
		return Line{"sudo", Warn, "sudo was not found: troupe asks for it to manage agents' units and keys"}
	}
	return Line{"sudo", OK, "sudo"}
}

func units(h Host) Line {
	if h.Units == nil {
		return Line{"units", Warn, "troupe's systemd unit could not be checked"}
	}
	if err := h.Units(); err != nil {
		return Line{"units", Warn, err.Error()} // each names its own fix
	}
	if _, err := os.Lstat(h.Retired); err == nil {
		return Line{"units", Note, "troupe's systemd unit is installed and current; " + h.Retired + " is an earlier troupe's, whose commands are gone: run the installer again to remove it"}
	}
	return Line{"units", OK, "troupe's systemd unit is installed and current"}
}

// plain is an error without its path, which the line already names.
func plain(err error) string {
	var p *os.PathError
	if errors.As(err, &p) {
		return p.Err.Error()
	}
	return err.Error()
}
