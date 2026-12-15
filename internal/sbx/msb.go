package sbx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Microsandbox names the backend that runs an agent's VM with microsandbox (msb) instead of
// Docker Sandbox. The zero Backend is Docker Sandbox.
const Microsandbox = "microsandbox"

// ErrUnsupported means a call has no microsandbox form: it belongs to Docker Sandbox alone
// (its secret records, templates, settings and environments).
var ErrUnsupported = errors.New("not available on microsandbox")

// Micro reports whether the runner drives microsandbox.
func (r Runner) Micro() bool { return r.Backend == Microsandbox }

// Program is the executable the runner calls: Binary when set, else the backend's own.
func (r Runner) Program() string {
	switch {
	case r.Binary != "":
		return r.Binary
	case r.Micro():
		return microProgram()
	}
	return "sbx"
}

// microProgram is msb: the one on PATH, else the user's own ~/.local/bin/msb, where a build
// installed without root lives and which a systemd unit's PATH does not include.
func microProgram() string {
	if found, err := exec.LookPath("msb"); err == nil {
		return found
	}
	if home, err := os.UserHomeDir(); err == nil {
		own := filepath.Join(home, ".local", "bin", "msb")
		if info, err := os.Stat(own); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return own
		}
	}
	return "msb"
}

// MicroInstalled reports whether msb can be run at all.
func MicroInstalled() bool {
	_, err := exec.LookPath(microProgram())
	return err == nil
}

// MicroHome is where troupe keeps microsandbox's state (VM disks, the image cache), apart from
// any microsandbox the user runs by hand: $TROUPE_MSB_HOME, else ~/.troupe/msb. It is not
// under ~/.local/share with troupe's other data: msb refuses a state folder any ancestor of
// which, below the home folder, another account could write to, and ~/.local is commonly
// group-writable (a 0002 umask makes it so). ~/.troupe is troupe's own, made private.
func MicroHome() string {
	if home := os.Getenv("TROUPE_MSB_HOME"); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".troupe", "msb")
}

// ensureMicroHome makes the folder MicroHome is in, private to the user, before msb is called.
// A folder that is already there is left as it is: if it is not private, msb says so.
func ensureMicroHome() error {
	if os.Getenv("TROUPE_MSB_HOME") != "" {
		return nil
	}
	return os.MkdirAll(filepath.Dir(MicroHome()), 0o700)
}

// EnsureMicroHome is ensureMicroHome for the one msb call made outside a Runner (the unit's start).
func EnsureMicroHome() error { return ensureMicroHome() }

// MicroEnv is the environment of every msb call: the caller's, with troupe's MSB_HOME.
func MicroEnv() []string {
	var env []string
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "MSB_HOME=") {
			env = append(env, v)
		}
	}
	return append(env, "MSB_HOME="+MicroHome())
}

// MicroKeyEnv is the environment of the two msb calls that are given an agent's keys (create
// and start): MicroEnv, the keys, and a temporary folder in memory. msb writes the VM's launch
// configuration, keys included, to a temporary file it has already unlinked; in /dev/shm that
// file never reaches a disk.
func MicroKeyEnv(keys []string) []string {
	var env []string
	for _, v := range MicroEnv() {
		if !strings.HasPrefix(v, "TMPDIR=") {
			env = append(env, v)
		}
	}
	return append(append(env, "TMPDIR=/dev/shm"), keys...)
}

// MicroExec is the msb form of an exec into name: stdin is passed by default, so there is no
// -i; the command follows "--".
func MicroExec(name, workdir, user string, tty bool, command ...string) []string {
	args := []string{"exec"}
	if workdir != "" {
		args = append(args, "--workdir", workdir)
	}
	if user != "" {
		args = append(args, "--user", user)
	}
	if tty {
		args = append(args, "--tty")
	}
	return append(append(args, name, "--"), command...)
}

// microArgs turns the sbx calls troupe makes for any agent into msb's: exec, stop and rm. Every
// other sbx call manages something microsandbox does not have.
func microArgs(args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, ErrUnsupported
	}
	switch args[0] {
	case "exec":
		rest := args[1:]
		workdir := ""
		for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
			switch rest[0] {
			case "-i":
				rest = rest[1:]
			case "--workdir", "-w":
				if len(rest) < 2 {
					return nil, ErrUnsupported
				}
				workdir, rest = rest[1], rest[2:]
			default:
				return nil, fmt.Errorf("%w: exec %s", ErrUnsupported, rest[0])
			}
		}
		if len(rest) < 2 {
			return nil, ErrUnsupported
		}
		return MicroExec(rest[0], workdir, "", false, rest[1:]...), nil
	case "stop":
		if len(args) != 2 {
			return nil, ErrUnsupported
		}
		// A budget for the guest's own shutdown; past it the call fails and the VM is left.
		return []string{"stop", "--timeout", "100", args[1]}, nil
	case "rm":
		if len(args) == 3 && args[2] == "--force" {
			return []string{"remove", "--force", args[1]}, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrUnsupported, args[0])
}

// microListing is one sandbox in msb ls --format json; microDetail, what msb inspect adds.
type microListing struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

type microDetail struct {
	Config struct {
		Resources struct {
			CPUs      int `json:"cpus"`
			MemoryMiB int `json:"memory_mib"`
		} `json:"resources"`
	} `json:"config"`
}

// microInventory lists microsandbox's sandboxes as Records. A sandbox has no ID of its own, so
// its creation time stands in: a VM removed and created again under one name gets a new one.
// Status is lowercased to sbx's words (running, stopped).
func (r Runner) microInventory(ctx context.Context) (map[string]Record, error) {
	out, err := r.rawMicro(ctx, Call{Args: []string{"ls", "--format", "json"}, Timeout: 30 * time.Second})
	if err != nil {
		return nil, err
	}
	var listed []microListing
	if err := json.Unmarshal(out, &listed); err != nil || listed == nil {
		return nil, ErrInventory
	}
	records := map[string]Record{}
	for _, l := range listed {
		if _, taken := records[l.Name]; taken || l.Name == "" || l.CreatedAt == "" {
			return nil, fmt.Errorf("%w: msb lists a sandbox twice or without a name", ErrInventory)
		}
		record := Record{Name: l.Name, ID: l.CreatedAt, Status: strings.ToLower(l.Status)}
		// A VM whose process died is stopped to every caller: nothing of it runs.
		if record.Status == "crashed" {
			record.Status = "stopped"
		}
		detail, err := r.rawMicro(ctx, Call{Args: []string{"inspect", l.Name, "--format", "json"}, Timeout: 30 * time.Second, Private: true})
		var d microDetail
		if err != nil || json.Unmarshal(detail, &d) != nil {
			return nil, ErrInventory
		}
		record.CPUs, record.MemoryMiB = d.Config.Resources.CPUs, d.Config.Resources.MemoryMiB
		records[l.Name] = record
	}
	return records, nil
}

// MicroCall runs an msb command that has no sbx counterpart (create, start, load, image rm).
func (r Runner) MicroCall(ctx context.Context, call Call) ([]byte, error) {
	if !r.Micro() {
		return nil, errors.New("not a microsandbox runner")
	}
	return r.rawMicro(ctx, call)
}

// MicroGone reports that no microsandbox VM process of name is left on this host: msb runs each
// VM as one "msb machine --name NAME" process.
func MicroGone(name string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.Trim(entry.Name(), "0123456789") != "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue // the process ended while being read
		}
		args := strings.Split(string(data), "\x00")
		if len(args) < 4 || filepath.Base(args[0]) != "msb" || args[1] != "machine" {
			continue
		}
		for i := 2; i+1 < len(args); i++ {
			if args[i] == "--name" && args[i+1] == name {
				return false
			}
		}
	}
	return true
}
