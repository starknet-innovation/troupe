package troupe

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeTroupe answers like troupe: its doctor fails or warns as FAKE_DOCTOR says, and it
// renders each unit as UNIT_TEXT plus the unit's name.
const fakeTroupe = `#!/bin/sh
case "$1" in
  version) echo "troupe 1.0.0" ;;
  doctor)
    case "$FAKE_DOCTOR" in
      slow) sleep 1 ;;
      fail) echo "This machine kvm: FAILED. /dev/kvm is not usable."; exit 1 ;;
      warn) echo "This machine msb: ACTION. microsandbox (msb) was not found." ;;
      *) echo "This machine kvm: ok." ;;
    esac ;;
  units) [ "$FAKE_RENDER" = fail ] && { echo "troupe: render failed" >&2; exit 1; }; printf '%s %s\n' "$UNIT_TEXT" "$3" ;;
esac
`

// installer is one install.sh run's machine: a home, a unit folder, and fakes first on PATH
// (sudo runs what it is given, logging it; systemctl only logs; uname reports FAKE_ARCH).
type installer struct {
	t                *testing.T
	home, bin, units string
	binary, previous string
	env              []string
}

func newInstaller(t *testing.T) *installer {
	dir := t.TempDir()
	i := &installer{t: t, home: filepath.Join(dir, "home"), bin: filepath.Join(dir, "bin"), units: filepath.Join(dir, "units"),
		binary: filepath.Join(dir, "troupe-build")}
	for _, d := range []string{i.home, i.bin, i.units} {
		os.MkdirAll(d, 0o755)
	}
	i.write(i.binary, fakeTroupe, 0o755)
	// sudo -n true passes only with FAKE_NOPASSWD; sudo -v fails with FAKE_VERIFY=fail.
	i.write(filepath.Join(i.bin, "sudo"), "#!/bin/sh\necho \"sudo $*\" >> \""+i.bin+"/calls\"\n"+
		"[ \"$1\" = -n ] && { [ -n \"$FAKE_NOPASSWD\" ]; exit; }\n"+
		"[ \"$1\" = -v ] && { [ \"$FAKE_VERIFY\" != fail ]; exit; }\nexec \"$@\"\n", 0o755)
	i.write(filepath.Join(i.bin, "systemctl"), "#!/bin/sh\necho \"systemctl $*\" >> \"$(dirname \"$0\")/calls\"\n", 0o755)
	// msb is on the PATH unless a test removes it.
	i.write(filepath.Join(i.bin, "msb"), "#!/bin/sh\n", 0o755)
	i.write(filepath.Join(i.bin, "id"), "#!/bin/sh\necho \"${FAKE_UID:-1000}\"\n", 0o755)
	i.write(filepath.Join(i.bin, "uname"), "#!/bin/sh\n[ \"$1\" = -m ] && { echo \"${FAKE_ARCH:-x86_64}\"; exit 0; }\necho Linux\n", 0o755)
	i.env = []string{"HOME=" + i.home, "PATH=" + i.bin + ":/usr/bin:/bin", "TROUPE_UNIT_DIR=" + i.units,
		"TROUPE_BINARY=" + i.binary, "UNIT_TEXT=v1"}
	return i
}

func (i *installer) write(path, text string, mode os.FileMode) {
	i.t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		i.t.Fatal(err)
	}
}

func (i *installer) run(env ...string) (int, string) {
	cmd := exec.Command("sh", "install.sh")
	cmd.Env = append(append([]string{}, i.env...), env...)
	out, _ := cmd.CombinedOutput()
	return cmd.ProcessState.ExitCode(), string(out)
}

func (i *installer) calls() string {
	data, _ := os.ReadFile(filepath.Join(i.bin, "calls"))
	return string(data)
}

func (i *installer) installed() string {
	data, err := os.ReadFile(filepath.Join(i.home, ".local/bin/troupe"))
	if err != nil {
		return ""
	}
	return string(data)
}

func TestInstallPutsTroupeInPlaceAndItsUnit(t *testing.T) {
	i := newInstaller(t)
	code, out := i.run()
	if code != 0 || i.installed() != fakeTroupe || !strings.Contains(out, "Next: troupe create TYPE --name NAME") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	// The one unit troupe ships, and nothing started or enabled: an agent's instance starts with it.
	entries, _ := os.ReadDir(i.units)
	if data, _ := os.ReadFile(filepath.Join(i.units, "hermes-vm@.service")); len(entries) != 1 || string(data) != "v1 hermes-vm@.service\n" {
		t.Fatalf("units %v: %q", entries, data)
	}
	if !strings.Contains(i.calls(), "systemctl daemon-reload") || strings.Contains(i.calls(), "enable") || strings.Contains(i.calls(), "start") {
		t.Fatalf("calls:\n%s", i.calls())
	}
	if strings.Contains(out, "msb was not found") {
		t.Fatalf("msb is on the PATH:\n%s", out)
	}
	// Run again with the same unit: nothing to install, so no sudo.
	os.Remove(filepath.Join(i.bin, "calls"))
	if code, out := i.run(); code != 0 || i.calls() != "" {
		t.Fatalf("exit %d, calls %q:\n%s", code, i.calls(), out)
	}
	// The unit of earlier versions goes, with its instances' links; a unit of another project's stays.
	retired, link := filepath.Join(i.units, "hermes-gateway@.service"), filepath.Join(i.units, "multi-user.target.wants/hermes-gateway@jane.service")
	other := filepath.Join(i.units, "sbx-daemon.service")
	os.MkdirAll(filepath.Dir(link), 0o755)
	i.write(retired, "old", 0o644)
	i.write(other, "not troupe's", 0o644)
	os.Symlink(retired, link)
	if code, out := i.run(); code != 0 || !strings.Contains(out, "removing the retired unit hermes-gateway@.service") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for path, stays := range map[string]bool{retired: false, link: false, other: true, filepath.Join(i.units, "hermes-vm@.service"): true} {
		if _, err := os.Lstat(path); (err == nil) != stays {
			t.Fatalf("%s: %v", path, err)
		}
	}
	// A changed unit is installed again, through sudo.
	if code, out := i.run("UNIT_TEXT=v2"); code != 0 || !strings.Contains(i.calls(), "sudo install") {
		t.Fatalf("exit %d, calls %q:\n%s", code, i.calls(), out)
	}
}

// A passwordless sudo is never verified: sudo-rs prompts on -v even under NOPASSWD, for a
// password a cloud user does not have.
func TestPasswordlessSudoIsNeverVerified(t *testing.T) {
	i := newInstaller(t)
	code, out := i.run("FAKE_NOPASSWD=1", "FAKE_VERIFY=fail")
	if code != 0 || strings.Contains(i.calls(), "sudo -v") || !strings.Contains(i.calls(), "sudo install") {
		t.Fatalf("exit %d, calls %q:\n%s", code, i.calls(), out)
	}
	// With a password, sudo -v asks; refused, nothing is installed.
	j := newInstaller(t)
	if code, out := j.run("FAKE_VERIFY=fail"); code == 0 || !strings.Contains(out, "sudo is needed") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// Without msb troupe is installed all the same, with its unit, and the user is told: create
// refuses until msb is there.
func TestWithoutMsbTheUserIsTold(t *testing.T) {
	i := newInstaller(t)
	os.Remove(filepath.Join(i.bin, "msb"))
	code, out := i.run("FAKE_DOCTOR=warn")
	if code != 0 || i.installed() != fakeTroupe || !strings.Contains(out, "microsandbox (msb) was not found: install it") ||
		!strings.Contains(out, "msb: ACTION") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	// msb in the user's own ~/.local/bin counts, as troupe finds it there.
	i.write(filepath.Join(i.home, ".local/bin/msb"), "#!/bin/sh\n", 0o755)
	if code, out := i.run(); code != 0 || strings.Contains(out, "was not found: install it") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// Over an existing troupe the installer says what it replaced; "Next: troupe create" is for a
// first install only (troupe update runs this installer).
func TestReplacingATroupeSaysWhatItReplaced(t *testing.T) {
	i := newInstaller(t)
	os.MkdirAll(filepath.Join(i.home, ".local/bin"), 0o755)
	i.write(filepath.Join(i.home, ".local/bin/troupe"), "#!/bin/sh\necho 'troupe 0.9.0'\n", 0o755)
	code, out := i.run()
	if code != 0 || !strings.Contains(out, "done. troupe 1.0.0 replaced troupe 0.9.0") || strings.Contains(out, "Next: troupe create") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	// One that cannot say its version (here, not executable) is still named.
	i = newInstaller(t)
	os.MkdirAll(filepath.Join(i.home, ".local/bin"), 0o755)
	i.write(filepath.Join(i.home, ".local/bin/troupe"), "the old troupe\n", 0o644)
	if code, out := i.run(); code != 0 || !strings.Contains(out, "done. troupe 1.0.0 replaced the previous troupe") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestInstallShowsWhatIsLeftToDo(t *testing.T) {
	i := newInstaller(t)
	if code, out := i.run("FAKE_DOCTOR=warn"); code != 0 || !strings.Contains(out, "msb: ACTION. microsandbox (msb) was not found.") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// Hardware troupe cannot do without undoes the install: no troupe, or the one that was there.
func TestInstallRefusesAMachineThatCannotHostAgents(t *testing.T) {
	i := newInstaller(t)
	code, out := i.run("FAKE_DOCTOR=fail")
	if code == 0 || i.installed() != "" || !strings.Contains(out, "/dev/kvm is not usable") || !strings.Contains(out, "troupe was not installed") {
		t.Fatalf("exit %d, installed %q:\n%s", code, i.installed(), out)
	}
	if i.calls() != "" {
		t.Fatalf("units installed: %s", i.calls())
	}
	i.write(filepath.Join(i.home, ".local/bin/troupe"), "the old troupe\n", 0o755)
	if code, out := i.run("FAKE_DOCTOR=fail"); code == 0 || i.installed() != "the old troupe\n" {
		t.Fatalf("exit %d, installed %q:\n%s", code, i.installed(), out)
	}
}

func TestInstallRefusesAMachineThatIsNotX86(t *testing.T) {
	i := newInstaller(t)
	if code, out := i.run("FAKE_ARCH=aarch64"); code == 0 || i.installed() != "" || !strings.Contains(out, "x86_64") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// A release download is installed only when it matches its published checksum.
func TestInstallChecksTheReleaseChecksum(t *testing.T) {
	i := newInstaller(t)
	release := t.TempDir()
	i.write(filepath.Join(release, "troupe-linux-amd64"), fakeTroupe, 0o644)
	sum := sha256.Sum256([]byte(fakeTroupe))
	env := []string{"TROUPE_BINARY=", "TROUPE_RELEASE=file://" + release}
	i.write(filepath.Join(release, "SHA256SUMS"), strings.Repeat("0", 64)+"  troupe-linux-amd64\n", 0o644)
	if code, out := i.run(env...); code == 0 || i.installed() != "" || !strings.Contains(out, "does not match the release's checksum") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	i.write(filepath.Join(release, "SHA256SUMS"), hex.EncodeToString(sum[:])+"  troupe-linux-amd64\n", 0o644)
	if code, out := i.run(env...); code != 0 || i.installed() != fakeTroupe {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// An install that fails after troupe was replaced puts the old one back, and the next run tries
// the step again.
func TestAFailedStepPutsTheOldTroupeBackAndIsRetried(t *testing.T) {
	i := newInstaller(t)
	os.MkdirAll(filepath.Join(i.home, ".local/bin"), 0o755)
	i.write(filepath.Join(i.home, ".local/bin/troupe"), "the old troupe\n", 0o755)
	if code, out := i.run("FAKE_RENDER=fail"); code == 0 || i.installed() != "the old troupe\n" {
		t.Fatalf("render failed: exit %d, installed %q:\n%s", code, i.installed(), out)
	}
	// The next run, with a troupe that renders, installs it.
	if code, out := i.run(); code != 0 || i.installed() != fakeTroupe || !strings.Contains(i.calls(), "sudo install") {
		t.Fatalf("retry: exit %d, calls %q:\n%s", code, i.calls(), out)
	}
}

func TestInstallRefusesRoot(t *testing.T) {
	i := newInstaller(t)
	if code, out := i.run("FAKE_UID=0"); code == 0 || i.installed() != "" || !strings.Contains(out, "not root") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// Ctrl+C during the install puts the old troupe back too.
func TestAnInterruptedInstallPutsTheOldTroupeBack(t *testing.T) {
	i := newInstaller(t)
	os.MkdirAll(filepath.Join(i.home, ".local/bin"), 0o755)
	i.write(filepath.Join(i.home, ".local/bin/troupe"), "the old troupe\n", 0o755)
	cmd := exec.Command("sh", "install.sh")
	cmd.Env = append(append([]string{}, i.env...), "FAKE_DOCTOR=slow")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait until the new troupe is in place and the doctor runs, then interrupt.
	for start := time.Now(); i.installed() != fakeTroupe; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("the new troupe was never installed")
		}
	}
	cmd.Process.Signal(os.Interrupt)
	cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code == 0 || i.installed() != "the old troupe\n" {
		t.Fatalf("exit %d, installed %q", code, i.installed())
	}
}
