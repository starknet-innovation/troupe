package sbx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeMsb is a microsandbox runner on a fake msb; a probe that runs fails the test, because a
// microsandbox runner must never ask sandboxd.
func fakeMsb(t *testing.T, body string) Runner {
	t.Helper()
	r := fakeSbx(t, body)
	r.Backend = Microsandbox
	r.Probe = func(context.Context) error { t.Error("a microsandbox call probed sandboxd"); return nil }
	return r
}

func TestMicroArgsTranslateOnlyTheSharedCalls(t *testing.T) {
	for _, c := range []struct{ in, want []string }{
		{[]string{"exec", "-i", "--workdir", "/opt/hermes", "ada", "sh", "-c", "x", "-i"},
			[]string{"exec", "--workdir", "/opt/hermes", "ada", "--", "sh", "-c", "x", "-i"}},
		{[]string{"exec", "ada", "cat", "--", "/f"}, []string{"exec", "ada", "--", "cat", "--", "/f"}},
		{[]string{"stop", "ada"}, []string{"stop", "--timeout", "100", "ada"}},
		{[]string{"rm", "ada", "--force"}, []string{"remove", "--force", "ada"}},
	} {
		got, err := microArgs(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %q %v, want %q", c.in, got, err, c.want)
		}
	}
	for _, in := range [][]string{{"secret", "ls", "--json"}, {"env", "create", "x"}, {"template", "ls"}, {"settings", "get", "k"},
		{"inspect", "ada", "--json"}, {"exec", "--privileged", "ada", "sh"}, {"exec", "ada"}, {"rm", "ada"}, {"ls", "--json"}, {}} {
		if _, err := microArgs(in); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%q: err %v, want ErrUnsupported", in, err)
		}
	}
}

func TestMicroOutputRunsMsbWithItsHomeAndNoProbe(t *testing.T) {
	t.Setenv("TROUPE_MSB_HOME", "/scratch/msb")
	t.Setenv("MSB_HOME", "/someone/elses")
	r := fakeMsb(t, `echo "$MSB_HOME|$*"`)
	out, err := r.Output(context.Background(), Call{Args: []string{"exec", "-i", "--workdir", "/w", "ada", "true"}})
	if err != nil || string(out) != "/scratch/msb|exec --workdir /w ada -- true\n" {
		t.Fatalf("out %q err %v", out, err)
	}
	log, _ := os.ReadFile(r.Log)
	if !strings.Contains(string(log), `$ msb ["exec" "--workdir" "/w" "ada" "--" "true"]`) {
		t.Errorf("log:\n%s", log)
	}
}

func TestMicroOutputRefusesSbxOnlyCallsWithoutRunning(t *testing.T) {
	r := fakeMsb(t, `touch "$0.ran"`)
	if _, err := r.Output(context.Background(), Call{Args: []string{"secret", "ls", "--global", "--json"}}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(r.Binary + ".ran"); err == nil {
		t.Fatal("msb ran an sbx-only call")
	}
}

func TestMicroInventoryReadsSizesAndIdentity(t *testing.T) {
	r := fakeMsb(t, `case "$1" in
ls) echo '[{"name":"ada","status":"Running","created_at":"2026-01-02T03:04:05Z","image":"i"},{"name":"bob","status":"Stopped","created_at":"2026-01-03T03:04:05Z"}]';;
inspect) [ "$2" = ada ] && echo '{"config":{"resources":{"cpus":8,"memory_mib":12288}}}' || echo '{"config":{"resources":{"cpus":2,"memory_mib":2048}}}';;
esac`)
	got, err := r.Inventory(context.Background())
	want := map[string]Record{
		"ada": {Name: "ada", ID: "2026-01-02T03:04:05Z", Status: "running", CPUs: 8, MemoryMiB: 12288},
		"bob": {Name: "bob", ID: "2026-01-03T03:04:05Z", Status: "stopped", CPUs: 2, MemoryMiB: 2048},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v err %v", got, err)
	}
}

func TestMicroInventoryRefusesWhatItCannotRead(t *testing.T) {
	for name, body := range map[string]string{
		"not an array":    `echo '{"sandboxes":[]}'`,
		"null":            `echo null`,
		"no identity":     `[ "$1" = ls ] && echo '[{"name":"ada","status":"Running"}]' || echo '{}'`,
		"a name twice":    `[ "$1" = ls ] && echo '[{"name":"a","status":"Running","created_at":"1"},{"name":"a","status":"Running","created_at":"2"}]' || echo '{}'`,
		"inspect failing": `[ "$1" = ls ] && echo '[{"name":"a","status":"Running","created_at":"1"}]' || exit 1`,
	} {
		if _, err := fakeMsb(t, body).Inventory(context.Background()); err == nil {
			t.Errorf("%s: read as an inventory", name)
		}
	}
	// No sandbox at all is an empty inventory, not an unreadable one.
	if got, err := fakeMsb(t, `echo '[]'`).Inventory(context.Background()); err != nil || len(got) != 0 {
		t.Errorf("empty: %v %v", got, err)
	}
}

func TestMicroCallIsOnlyForMicrosandbox(t *testing.T) {
	if _, err := fakeSbx(t, `echo ran`).MicroCall(context.Background(), Call{Args: []string{"create"}}); err == nil {
		t.Fatal("a Docker Sandbox runner ran an msb call")
	}
}

func TestProgramFollowsTheBackend(t *testing.T) {
	if (Runner{}).Program() != "sbx" || filepath.Base((Runner{Backend: Microsandbox}).Program()) != "msb" || (Runner{Binary: "/x", Backend: Microsandbox}).Program() != "/x" {
		t.Fatal("wrong program")
	}
}

// TestMain lets this test binary stand in for a VM process: started as "msb machine --name
// NAME" with the helper variable set, it only waits to be killed.
func TestMain(m *testing.M) {
	if os.Getenv("TROUPE_TEST_VM_PROCESS") == "1" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestMicroGoneSeesAVMProcessByItsName(t *testing.T) {
	name := fmt.Sprintf("gone-test-%d", os.Getpid())
	if !MicroGone(name) {
		t.Fatal("a VM process was found for a name nothing uses")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	vm := &exec.Cmd{Path: self, Args: []string{"msb", "machine", "--name", name, "--vcpus", "1"},
		Env: append(os.Environ(), "TROUPE_TEST_VM_PROCESS=1")}
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { vm.Process.Kill(); vm.Wait() }()
	if MicroGone(name) {
		t.Fatal("a running VM process was not seen")
	}
	// Another VM's process, or another program's, is not this agent's.
	if !MicroGone(name+"-other") || !MicroGone("machine") {
		t.Fatal("a VM process of another name counted")
	}
	vm.Process.Kill()
	vm.Wait()
	if !MicroGone(name) {
		t.Fatal("a VM process that ended still counts")
	}
}

func TestMicroKeyEnvKeepsKeysOffDiskAndOutOfOtherCalls(t *testing.T) {
	t.Setenv("TMPDIR", "/var/tmp")
	t.Setenv("TROUPE_MSB_HOME", "/scratch/msb")
	env := MicroKeyEnv([]string{"PROVIDER_API_KEY=k"})
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"\nTMPDIR=/dev/shm\n", "\nMSB_HOME=/scratch/msb\n", "\nPROVIDER_API_KEY=k\n"} {
		if !strings.Contains(joined, want) {
			t.Errorf("key environment lacks %q", strings.TrimSpace(want))
		}
	}
	if strings.Contains(joined, "TMPDIR=/var/tmp") {
		t.Error("the caller's temporary folder, which may be on disk, was kept")
	}
	// A keyed call gets them; its log shows only the arguments.
	r := fakeMsb(t, `echo "$PROVIDER_API_KEY|$TMPDIR"`)
	out, err := r.MicroCall(context.Background(), Call{Args: []string{"start", "ada"}, Keys: []string{"PROVIDER_API_KEY=k-secret"}})
	if err != nil || string(out) != "k-secret|/dev/shm\n" {
		t.Fatalf("keyed call: %q %v", out, err)
	}
	if log, _ := os.ReadFile(r.Log); strings.Count(string(log), "k-secret") != 1 {
		// Once: the fake prints it on stdout, which a real msb never does; never from troupe.
		t.Fatalf("the key is in the log other than as the fake's own output:\n%s", log)
	}
	if plain, _ := r.MicroCall(context.Background(), Call{Args: []string{"ls"}}); strings.Contains(string(plain), "k-secret") {
		t.Fatal("a call without keys saw one")
	}
}

func TestMicroProgramFallsBackToTheUsersOwnBuild(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	if MicroInstalled() {
		t.Fatal("msb found where there is none")
	}
	own := filepath.Join(home, ".local", "bin", "msb")
	os.MkdirAll(filepath.Dir(own), 0o700)
	if err := os.WriteFile(own, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A unit's PATH has no ~/.local/bin: the user's own build is still found.
	if !MicroInstalled() || (Runner{Backend: Microsandbox}).Program() != own {
		t.Fatalf("program %s", (Runner{Backend: Microsandbox}).Program())
	}
}

func TestMicroHomeIsAPrivateFolderOfTroupesOwn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TROUPE_MSB_HOME", "")
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "shared-data"))
	if got := MicroHome(); got != filepath.Join(home, ".troupe", "msb") {
		t.Fatalf("home %s", got)
	}
	// A call makes the folder msb's state goes in, private, whatever the umask.
	old := syscall.Umask(0o002)
	defer syscall.Umask(old)
	if _, err := fakeMsb(t, `echo "$MSB_HOME"`).MicroCall(context.Background(), Call{Args: []string{"ls"}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(home, ".troupe"))
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("folder %v %v", info, err)
	}
}
