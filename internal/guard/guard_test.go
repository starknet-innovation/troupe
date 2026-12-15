package guard

import (
	"bufio"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The lock is the same flock(2) the bash guard and util-linux flock take, in both directions.
func TestLockExcludesShellFlock(t *testing.T) {
	paths := Paths{Pairs: t.TempDir()}
	file := filepath.Join(paths.Pairs, "maintenance.lock")

	// -o: only flock itself holds the lock, so reaping it releases the lock; the group kill
	// also stops its command.
	holder := exec.Command("flock", "-o", file, "sh", "-c", "echo locked; sleep 30")
	holder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, _ := holder.StdoutPipe()
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	if line, _ := bufio.NewReader(stdout).ReadString('\n'); strings.TrimSpace(line) != "locked" {
		t.Fatalf("holder said %q", line)
	}
	if _, err := Acquire(paths); !errors.Is(err, ErrBusy) {
		t.Fatalf("acquire while the shell holds the lock: %v", err)
	}
	syscall.Kill(-holder.Process.Pid, syscall.SIGKILL)
	holder.Wait()

	lock, err := Acquire(paths)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	if err := exec.Command("flock", "-n", file, "true").Run(); err == nil {
		t.Fatal("shell flock succeeded while troupe holds the lock")
	}
	lock.Release()
	if err := exec.Command("flock", "-n", file, "true").Run(); err != nil {
		t.Fatalf("shell flock after release: %v", err)
	}
}
