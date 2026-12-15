package doctor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ready is a machine that passes every check: fake device files, a 32 GiB, 8 core machine
// with 500 GiB free, and programs that answer like this host's.
func ready(t *testing.T) Host {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kvm"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	answers := map[string]string{
		"systemctl --version":                         "systemd 259 (259.5-0ubuntu3.4)\n+PAM\n",
		"systemd-creds --version":                     "systemd 259 (259.5-0ubuntu3.4)\n",
		"systemd-analyze has-tpm2 --quiet":            "",
		"docker version --format {{.Server.Version}}": "29.9.0\n",
		"docker buildx version":                       "github.com/docker/buildx v0.38.0\n",
		"/usr/bin/msb --version":                      "msb 0.8.5\n",
	}
	return Host{
		Arch: "amd64", KVM: filepath.Join(dir, "kvm"),
		Run: func(name string, args ...string) (string, error) {
			out, ok := answers[strings.Join(append([]string{name}, args...), " ")]
			if !ok {
				return "", errors.New("not found")
			}
			return out, nil
		},
		LookPath: func(name string) (string, error) { return "/usr/bin/" + filepath.Base(name), nil },
		Units:    func() error { return nil },
		Msb:      "msb",
	}
}

func levels(lines []Line) map[string]Level {
	m := map[string]Level{}
	for _, l := range lines {
		m[l.Name] = l.Level
	}
	return m
}

func TestAReadyMachinePassesEveryCheck(t *testing.T) {
	lines := Check(ready(t))
	for _, l := range lines {
		if l.Level != OK {
			t.Errorf("%s: %d %s", l.Name, l.Level, l.Message)
		}
	}
	if len(lines) != 8 || Failed(lines) {
		t.Fatalf("lines %v", lines)
	}
}

// Each piece of hardware troupe cannot do without fails the check.
func TestMissingHardwareFails(t *testing.T) {
	for name, c := range map[string]struct {
		line   string
		break_ func(*Host)
		want   string
	}{
		"an arm CPU":    {"cpu", func(h *Host) { h.Arch = "arm64" }, "x86_64"},
		"no KVM":        {"kvm", func(h *Host) { os.Remove(h.KVM) }, "virtualization"},
		"KVM not yours": {"kvm", func(h *Host) { os.Chmod(h.KVM, 0) }, "kvm group"},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "KVM not yours" && os.Geteuid() == 0 {
				t.Skip("root opens any file")
			}
			h := ready(t)
			c.break_(&h)
			lines := Check(h)
			var got Line
			for _, l := range lines {
				if l.Name == c.line {
					got = l
				}
			}
			if got.Level != Fail || !strings.Contains(got.Message, c.want) || !Failed(lines) {
				t.Fatalf("%+v", got)
			}
			for other, level := range levels(lines) {
				if other != c.line && level != OK {
					t.Errorf("%s also %d", other, level)
				}
			}
		})
	}
}

// Software can be installed later: each missing piece asks for action and never fails.
func TestMissingSoftwareWarns(t *testing.T) {
	for name, c := range map[string]struct {
		line   string
		answer string // the program call that answers differently
		out    string // "" means it fails
	}{
		"no systemd":     {"systemd", "systemctl --version", ""},
		"no Docker":      {"docker", "docker version --format {{.Server.Version}}", ""},
		"no buildx":      {"docker", "docker buildx version", ""},
		"a broken msb":   {"msb", "/usr/bin/msb --version", ""},
		"no msb version": {"msb", "/usr/bin/msb --version", "usage: msb\n"},
	} {
		t.Run(name, func(t *testing.T) {
			h := ready(t)
			run := h.Run
			h.Run = func(program string, args ...string) (string, error) {
				if strings.Join(append([]string{program}, args...), " ") == c.answer {
					if c.out == "" {
						return "", errors.New("not found")
					}
					return c.out, nil
				}
				return run(program, args...)
			}
			lines := Check(h)
			if got := levels(lines); got[c.line] != Warn || Failed(lines) {
				t.Fatalf("%v", lines)
			}
		})
	}
	h := ready(t)
	h.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	if got := levels(Check(h)); got["sudo"] != Warn || got["msb"] != Warn {
		t.Fatalf("no sudo, no msb: %v", got)
	}
	h = ready(t)
	h.Retired = filepath.Join(t.TempDir(), "hermes-gateway@.service")
	if lines := Check(h); levels(lines)["units"] != OK {
		t.Fatalf("no retired unit: %v", lines)
	}
	os.WriteFile(h.Retired, nil, 0o644)
	if lines := Check(h); levels(lines)["units"] != Note || !strings.Contains(lines[7].Message, "hermes-gateway@.service is an earlier troupe's") {
		t.Fatalf("a retired unit: %v", lines)
	}
	h.Units = func() error { return errors.New("hermes-vm@.service is not installed: run the installer again") }
	if lines := Check(h); levels(lines)["units"] != Warn || !strings.Contains(lines[7].Message, "run the installer again") {
		t.Fatalf("units: %v", lines)
	}
}

// A TPM that only lacks systemd's libraries (Ubuntu's cloud image on EC2) names them, not the
// firmware; anything else missing keeps the general advice.
func TestKeysLineNamesMissingTPMLibraries(t *testing.T) {
	for name, c := range map[string]struct {
		hasTPM2 string
		want    string
	}{
		"only libraries": {"partial\n+firmware\n+driver\n+system\n+subsystem\n-libraries\n  +libtss2-esys.so.0\n  -libtss2-rc.so.0\n  +libtss2-mu.so.0\n", "lacks its libraries (libtss2-rc.so.0)"},
		"no firmware":    {"no\n-firmware\n-driver\n+system\n+subsystem\n-libraries\n  -libtss2-rc.so.0\n", "enable it in the firmware"},
		"no answer":      {"", "enable it in the firmware"},
	} {
		t.Run(name, func(t *testing.T) {
			h := ready(t)
			run := h.Run
			h.Run = func(program string, args ...string) (string, error) {
				switch strings.Join(append([]string{program}, args...), " ") {
				case "systemd-analyze has-tpm2 --quiet":
					return "", errors.New("exit status 16")
				case "systemd-analyze has-tpm2":
					return c.hasTPM2, errors.New("exit status 16")
				}
				return run(program, args...)
			}
			for _, l := range Check(h) {
				if l.Name == "keys" && (l.Level != Note || !strings.Contains(l.Message, c.want)) {
					t.Fatalf("%+v", l)
				}
			}
		})
	}
}

// Keys below the TPM are a note naming what they get, never in the way: create asks instead.
func TestKeysLineNamesTheTier(t *testing.T) {
	for name, c := range map[string]struct {
		answer, out string // the program call that answers differently; "" out means it fails
		level       Level
		want        string
	}{
		"a TPM":               {"", "", OK, "sealed by this machine's TPM"},
		"no TPM":              {"systemd-analyze has-tpm2 --quiet", "", Note, "host key only"},
		"no systemd-creds":    {"systemd-creds --version", "", Note, "plain files"},
		"systemd before 256":  {"systemctl --version", "systemd 255 (255.4-1ubuntu8)\n", Note, "plain files"},
		"has-tpm2 before 257": {"systemd-analyze has-tpm2 --quiet", "fallback", OK, "sealed by this machine's TPM"},
	} {
		t.Run(name, func(t *testing.T) {
			h := ready(t)
			run := h.Run
			h.Run = func(program string, args ...string) (string, error) {
				call := strings.Join(append([]string{program}, args...), " ")
				if c.out == "fallback" {
					// systemd 256: only systemd-creds has the verb.
					if call == "systemd-creds has-tpm2 --quiet" {
						return "", nil
					}
					if call == c.answer {
						return "", errors.New("unknown verb")
					}
				} else if call == c.answer {
					if c.out == "" {
						return "", errors.New("not found")
					}
					return c.out, nil
				}
				return run(program, args...)
			}
			lines := Check(h)
			var got Line
			for _, l := range lines {
				if l.Name == "keys" {
					got = l
				}
			}
			if got.Level != c.level || !strings.Contains(got.Message, c.want) || Failed(lines) {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// An older systemd is worth knowing, but troupe may still work on it: a note, never in the way.
func TestAnOlderSystemdIsANote(t *testing.T) {
	h := ready(t)
	run := h.Run
	h.Run = func(program string, args ...string) (string, error) {
		if program == "systemctl" {
			return "systemd 257 (257.4-1ubuntu3)\n", nil
		}
		return run(program, args...)
	}
	if got := levels(Check(h)); got["systemd"] != Note {
		t.Fatalf("%v", got)
	}
}

// The msb line says what it could tell and what only a VM can: the TLS bypass is create's check.
func TestTheMsbLineNamesTheVersionAndLeavesTheBypassToCreate(t *testing.T) {
	for _, l := range Check(ready(t)) {
		if l.Name == "msb" && (l.Level != OK || !strings.Contains(l.Message, "msb 0.8.5") || !strings.Contains(l.Message, "create checks")) {
			t.Fatalf("%+v", l)
		}
	}
}
