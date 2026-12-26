package msb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeMsb is a runner on a shell script standing in for msb.
func fakeMsb(t *testing.T, body string) Runner {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "msb")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TROUPE_MSB_HOME", filepath.Join(dir, "home"))
	return Runner{Binary: binary, Log: filepath.Join(dir, "native.log")}
}

func TestOutputRunsMsbWithItsHomeAndLogsEverything(t *testing.T) {
	t.Setenv("MSB_HOME", "/someone/elses")
	r := fakeMsb(t, `echo "$MSB_HOME|$*"; echo "chatter" >&2`)
	t.Setenv("TROUPE_MSB_HOME", "/scratch/msb")
	out, err := r.Output(context.Background(), Call{Args: Guest{Name: "ada", Workdir: "/w", User: "root", Command: []string{"true", "-i"}}.args(false)})
	if err != nil || string(out) != "/scratch/msb|exec --workdir /w --user root ada -- true -i\n" {
		t.Fatalf("out %q err %v", out, err)
	}
	log, _ := os.ReadFile(r.Log)
	for _, want := range []string{`$ msb ["exec" "--workdir" "/w" "--user" "root" "ada" "--" "true" "-i"]`, "/scratch/msb|exec", "chatter"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if info, _ := os.Stat(r.Log); info.Mode().Perm() != 0o600 {
		t.Errorf("log mode %v", info.Mode().Perm())
	}
}

// msb reads a secret's value from the variable of its name whenever it starts a VM: no msb call
// sees the operator's environment, only what it needs of it, with its temporary files in memory.
func TestAnMsbCallNeverSeesTheOperatorsEnvironment(t *testing.T) {
	t.Setenv("GH_TOKEN", "the-operators-own")
	t.Setenv("MSB_PATH", "/someone/elses/msb")
	t.Setenv("TMPDIR", "/var/tmp")
	t.Setenv("LC_ALL", "C.UTF-8")
	r := fakeMsb(t, `[ "$1" = ls ] && echo '[{"name":"ada","created_at":"1","status":"Running"}]' || env`)
	answers := map[string]func() ([]byte, error){
		"a call": func() ([]byte, error) { return r.Output(context.Background(), Call{Args: []string{"stop"}}) },
		"an exec": func() ([]byte, error) {
			return r.Exec(context.Background(), Guest{Name: "ada", Command: []string{"x"}}, Call{})
		},
		"a keyed call": func() ([]byte, error) {
			return r.Output(context.Background(), Call{Args: []string{"start"}, Keys: []string{"MODEL_API_KEY=k"}})
		},
	}
	for title, run := range answers {
		out, err := run()
		if err != nil {
			t.Fatalf("%s: %v", title, err)
		}
		lines := "\n" + string(out)
		for _, want := range []string{"\nTMPDIR=/dev/shm\n", "\nLC_ALL=C.UTF-8\n", "\nHOME=", "\nPATH=", "\nMSB_HOME=" + Home() + "\n"} {
			if !strings.Contains(lines, want) {
				t.Errorf("%s lacks %q:\n%s", title, want, out)
			}
		}
		if strings.Contains(lines, "GH_TOKEN") || strings.Contains(lines, "MSB_PATH") || strings.Contains(lines, "TMPDIR=/var/tmp") {
			t.Errorf("%s sees the operator's environment:\n%s", title, out)
		}
		if strings.Contains(lines, "MODEL_API_KEY=k") != (title == "a keyed call") {
			t.Errorf("%s and the keys:\n%s", title, out)
		}
	}
}

// msb exec boots a stopped VM: nothing is run in a VM msb does not list as running.
func TestNothingRunsInAVMThatIsNotRunning(t *testing.T) {
	for _, listed := range []string{`[{"name":"ada","created_at":"1","status":"Stopped"}]`, `[]`} {
		r := fakeMsb(t, `[ "$1" = ls ] && echo '`+listed+`' || echo EXECUTED`)
		if out, err := r.Exec(context.Background(), Guest{Name: "ada", Command: []string{"x"}}, Call{}); !errors.Is(err, ErrNotRunning) {
			t.Fatalf("exec with %s: %q %v", listed, out, err)
		}
		if err := r.Attach(context.Background(), Guest{Name: "ada", Command: []string{"x"}}, nil, nil, nil); !errors.Is(err, ErrNotRunning) {
			t.Fatalf("attach with %s: %v", listed, err)
		}
	}
}

func TestNonzeroExitIsAnError(t *testing.T) {
	r := fakeMsb(t, `exit 3`)
	if _, err := r.Output(context.Background(), Call{Args: []string{"exec", "x"}}); err == nil || errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
}

// A hung msb is asked to stop at the deadline and killed if it ignores that.
func TestTimeoutStopsAHungCall(t *testing.T) {
	r := fakeMsb(t, `trap '' TERM; sleep 30`)
	start := time.Now()
	_, err := r.Output(context.Background(), Call{Args: []string{"exec", "x"}, Timeout: 300 * time.Millisecond})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("took %s", elapsed)
	}
}

// A detached call runs in its own process group, out of reach of the terminal's Ctrl+C.
func TestDetachedCallHasItsOwnProcessGroup(t *testing.T) {
	r := fakeMsb(t, `ps -o pgid= -p $$`)
	own := fmt.Sprint(syscall.Getpgrp())
	out, err := r.Output(context.Background(), Call{Args: []string{"x"}})
	if err != nil || strings.TrimSpace(string(out)) != own {
		t.Fatalf("attached call: group %q (ours %s) %v", out, own, err)
	}
	r.Detached = true
	out, err = r.Output(context.Background(), Call{Args: []string{"x"}})
	if err != nil || strings.TrimSpace(string(out)) == own {
		t.Fatalf("detached call shares our group %q: %v", out, err)
	}
}

// A VM that prints without end is stopped at the limit instead of filling the host's memory.
func TestEndlessOutputIsStoppedAtTheLimit(t *testing.T) {
	r := fakeMsb(t, `exec yes`)
	start := time.Now()
	out, err := r.Output(context.Background(), Call{Args: []string{"exec"}, Private: true, Limit: 1 << 20, Timeout: time.Minute})
	if !errors.Is(err, ErrTooLarge) || out != nil || time.Since(start) > 15*time.Second {
		t.Fatalf("err %v, %d bytes kept, after %v", err, len(out), time.Since(start))
	}
}

// Output from a VM reaches the log escaped, and the log stops growing at its cap.
func TestLogIsEscapedAndCapped(t *testing.T) {
	r := fakeMsb(t, `printf 'hello \033]0;owned\007 world\n' >&2`)
	if _, err := r.Output(context.Background(), Call{Args: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(r.Log)
	if bytes.ContainsAny(data, "\x1b\x07") || !bytes.Contains(data, []byte(`\x1b]0;owned\x07`)) {
		t.Fatalf("log %q", data)
	}
	// Every non-ASCII byte too: a raw 0x9b, U+009B in UTF-8, and text such as U+06DB whose
	// continuation byte 0x9b is CSI to an 8-bit terminal.
	file2, _ := os.CreateTemp(t.TempDir(), "log")
	LogWriter(file2).Write([]byte("a\x9b[2Jb\xc2\x9bc\xdb\x9bd"))
	file2.Close()
	if raw, _ := os.ReadFile(file2.Name()); string(raw) != `a\x9b[2Jb\xc2\x9bc\xdb\x9bd` {
		t.Fatalf("log %q", raw)
	}
	file, _ := os.OpenFile(r.Log, os.O_WRONLY|os.O_APPEND, 0o600)
	file.Truncate(MaxLog - 10)
	LogWriter(file).Write(bytes.Repeat([]byte("x"), 1000))
	file.Close()
	if info, _ := os.Stat(r.Log); info.Size() > MaxLog {
		t.Fatalf("log grew to %d", info.Size())
	}
	// One call's flood stops at its own budget, leaving room for the calls after it.
	flood, _ := os.CreateTemp(t.TempDir(), "log")
	LogWriter(flood).Write(bytes.Repeat([]byte("y"), 3*MaxCallLog))
	LogWriter(flood).Write([]byte("next call"))
	flood.Close()
	if data, _ = os.ReadFile(flood.Name()); len(data) != MaxCallLog+len("next call") {
		t.Fatalf("flood wrote %d bytes", len(data))
	}
}

func TestInventoryReadsSizesSecretsAndIdentity(t *testing.T) {
	r := fakeMsb(t, `case "$1" in
ls) echo '[{"name":"ada","status":"Running","created_at":"2026-01-02T03:04:05Z","image":"i"},{"name":"bob","status":"Crashed","created_at":"2026-01-03T03:04:05Z"}]';;
inspect) [ "$2" = ada ] && echo '{"config":{"resources":{"cpus":8,"memory_mib":12288},"network":{"secrets":{"secrets":[{"env_var":"PROVIDER_API_KEY","allowed_hosts":[{"exact":"api.example.com"},{"exact":"example.com"}],"placeholder":"$MSB_PROVIDER_API_KEY"}]}}}}' || echo '{"config":{"resources":{"cpus":2,"memory_mib":2048}}}';;
esac`)
	got, err := r.Inventory(context.Background())
	want := map[string]Record{
		"ada": {Name: "ada", ID: "2026-01-02T03:04:05Z", Status: "running", Image: "i", Inspected: true, CPUs: 8, MemoryMiB: 12288,
			Secrets: []Secret{{Env: "PROVIDER_API_KEY", Hosts: []string{"api.example.com", "example.com"}}}},
		"bob": {Name: "bob", ID: "2026-01-03T03:04:05Z", Status: "stopped", Inspected: true, CPUs: 2, MemoryMiB: 2048},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v err %v", got, err)
	}
}

// One VM msb cannot inspect is listed without sizes; the others are read as ever.
func TestInventoryKeepsTheOthersWhenOneInspectFails(t *testing.T) {
	for name, broken := range map[string]string{"failing": `exit 1`, "not JSON": `echo oops`, "no sizes": `echo '{}'`} {
		r := fakeMsb(t, `case "$1" in
ls) echo '[{"name":"ada","status":"Running","created_at":"1"},{"name":"bob","status":"Running","created_at":"2"}]';;
inspect) if [ "$2" = ada ]; then `+broken+`; else echo '{"config":{"resources":{"cpus":2,"memory_mib":2048}}}'; fi;;
esac`)
		got, err := r.Inventory(context.Background())
		want := map[string]Record{
			"ada": {Name: "ada", ID: "1", Status: "running"},
			"bob": {Name: "bob", ID: "2", Status: "running", Inspected: true, CPUs: 2, MemoryMiB: 2048},
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v err %v", name, got, err)
		}
	}
}

func TestInventoryRefusesAListingItCannotRead(t *testing.T) {
	for name, body := range map[string]string{
		"not an array": `echo '{"sandboxes":[]}'`,
		"null":         `echo null`,
		"ls failing":   `exit 1`,
		"no identity":  `[ "$1" = ls ] && echo '[{"name":"ada","status":"Running"}]' || echo '{}'`,
		"a name twice": `[ "$1" = ls ] && echo '[{"name":"a","status":"Running","created_at":"1"},{"name":"a","status":"Running","created_at":"2"}]' || echo '{}'`,
	} {
		if _, err := fakeMsb(t, body).Inventory(context.Background()); err == nil {
			t.Errorf("%s: read as an inventory", name)
		}
	}
	// No VM at all is an empty inventory, not an unreadable one.
	if got, err := fakeMsb(t, `echo '[]'`).Inventory(context.Background()); err != nil || len(got) != 0 {
		t.Errorf("empty: %v %v", got, err)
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

func TestGoneSeesAVMProcessByItsName(t *testing.T) {
	name := fmt.Sprintf("gone-test-%d", os.Getpid())
	if !Gone(name) {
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
	if Gone(name) {
		t.Fatal("a running VM process was not seen")
	}
	// Another VM's process, or another program's, is not this agent's.
	if !Gone(name+"-other") || !Gone("machine") {
		t.Fatal("a VM process of another name counted")
	}
	vm.Process.Kill()
	vm.Wait()
	if !Gone(name) {
		t.Fatal("a VM process that ended still counts")
	}
}

func TestKeyedCallKeepsKeysOffDiskAndOutOfTheLogAndOtherCalls(t *testing.T) {
	t.Setenv("TMPDIR", "/var/tmp")
	r := fakeMsb(t, `echo "${PROVIDER_API_KEY:+set}|$TMPDIR"`)
	out, err := r.Output(context.Background(), Call{Args: []string{"start", "ada"}, Keys: []string{"PROVIDER_API_KEY=k-secret"}})
	if err != nil || string(out) != "set|/dev/shm\n" {
		t.Fatalf("keyed call: %q %v", out, err)
	}
	if log, _ := os.ReadFile(r.Log); strings.Contains(string(log), "k-secret") {
		t.Fatalf("the key is in the log:\n%s", log)
	}
	if plain, _ := r.Output(context.Background(), Call{Args: []string{"ls"}}); string(plain) != "|/dev/shm\n" {
		t.Fatalf("a call without keys: %q", plain)
	}
}

// serve stands in for the two places the pinned files come from: msb is a script, and fetched counts the requests.
func serve(t *testing.T) (home string, fetched *atomic.Int32, body map[string][]byte) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TROUPE_MSB", "")
	t.Setenv("TROUPE_MSB_HOME", "")
	body, fetched = map[string][]byte{"/msb": []byte("#!/bin/sh\necho \"[$*]\"\n"), "/kernel": []byte("kernel")}, new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched.Add(1)
		w.Write(body[r.URL.Path])
	}))
	saved := pinned
	t.Cleanup(func() { pinned = saved; server.Close() })
	sum := func(path string) string { s := sha256.Sum256(body[path]); return hex.EncodeToString(s[:]) }
	pinned = []file{{Name: "msb", URL: server.URL + "/msb", SHA256: sum("/msb"), Mode: 0o755},
		{Name: "libkrunfw.so.1", URL: server.URL + "/kernel", SHA256: sum("/kernel"), Mode: 0o644}}
	return home, fetched, body
}

// The first call downloads the pinned msb, whatever msb the machine has; later ones do not.
func TestTheFirstCallDownloadsTroupesOwnMsb(t *testing.T) {
	home, fetched, _ := serve(t)
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "msb"), []byte("#!/bin/sh\necho other\n"), 0o755)
	t.Setenv("PATH", other+":"+os.Getenv("PATH"))
	r := Runner{Log: filepath.Join(t.TempDir(), "log")}
	for range 2 {
		if out, err := r.Output(context.Background(), Call{Args: []string{"ls"}}); err != nil || string(out) != "[ls]\n" {
			t.Fatalf("%q %v", out, err)
		}
	}
	if fetched.Load() != 2 {
		t.Fatalf("%d downloads, want each file once", fetched.Load())
	}
	dir := filepath.Join(home, ".local", "share", "troupe", "msb")
	if data, _ := os.ReadFile(filepath.Join(dir, "current", "libkrunfw.so.1")); string(data) != "kernel" {
		t.Fatalf("kernel library %q", data)
	}
	// Another troupe's build was in use: current follows this one's again.
	os.Remove(filepath.Join(dir, "current"))
	os.Symlink("0.0.0-1", filepath.Join(dir, "current"))
	if err := Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if to, _ := os.Readlink(filepath.Join(dir, "current")); to != Build {
		t.Fatalf("current is %s", to)
	}
}

// A build that lost a file is downloaded again.
func TestADamagedBuildIsReplaced(t *testing.T) {
	home, _, _ := serve(t)
	for _, name := range []string{"msb", "libkrunfw.so.1"} {
		if err := Ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join(home, ".local", "share", "troupe", "msb", Build, name))
		if err := Ensure(context.Background()); err != nil || !installed() {
			t.Fatalf("without %s: %v", name, err)
		}
	}
}

// A file that is not the pinned one, or cut short, installs nothing and leaves nothing.
func TestABadDownloadLeavesNothing(t *testing.T) {
	for path, bad := range map[string]func([]byte) []byte{
		"/msb":    func(b []byte) []byte { return b[:len(b)-5] },
		"/kernel": func(b []byte) []byte { return append(b, '!') },
	} {
		home, _, body := serve(t)
		good := body[path]
		body[path] = bad(append([]byte{}, good...))
		if err := Ensure(context.Background()); err == nil || installed() {
			t.Fatalf("%s: installed (%v)", path, err)
		}
		if left, _ := os.ReadDir(filepath.Join(home, ".local", "share", "troupe", "msb")); len(left) != 0 {
			t.Fatalf("%s: left %v", path, left)
		}
		body[path] = good
		if err := Ensure(context.Background()); err != nil || !installed() {
			t.Fatalf("%s: the next try: %v", path, err)
		}
	}
}

func TestTwoDownloadsAtOnceBothWork(t *testing.T) {
	home, _, _ := serve(t)
	errs := make(chan error, 4)
	for range cap(errs) {
		go func() { errs <- Ensure(context.Background()) }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(home, ".local", "share", "troupe", "msb")); !installed() || len(left) != 2 {
		t.Fatalf("left %v", left)
	}
}

func TestHomeIsAPrivateFolderOfTroupesOwn(t *testing.T) {
	r := fakeMsb(t, `echo "$MSB_HOME"`)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TROUPE_MSB_HOME", "")
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "shared-data"))
	if got := Home(); got != filepath.Join(home, ".troupe", "msb") {
		t.Fatalf("home %s", got)
	}
	// A call makes the folder msb's state goes in, private, whatever the umask.
	old := syscall.Umask(0o002)
	defer syscall.Umask(old)
	if _, err := r.Output(context.Background(), Call{Args: []string{"ls"}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(home, ".troupe"))
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("folder %v %v", info, err)
	}
}

// Metrics reads msb's own answer, as a running VM of this build gave it (2026-12-21), and keeps
// only what watch shows: memory in use is the limit less what the guest says is available, the
// disk's size is used plus free.
func TestMetricsReadsWhatMsbMeasures(t *testing.T) {
	r := fakeMsb(t, `[ "$*" = "metrics --format json" ] && cat <<'JSON'
[{"cpu_percent": 2.634852886199951, "cpus": 4, "disk_read_bytes": 970659840, "disk_write_bytes": 3538350080,
  "memory_available_bytes": 5451915264, "memory_bytes": 990535680, "memory_host_resident_bytes": 3541827584,
  "memory_limit_bytes": 6442450944, "name": "hermes-lab", "net_rx_bytes": 236740078, "net_tx_bytes": 3474918,
  "state": "running", "timestamp": "2026-12-21T18:48:17.526+00:00", "upper_free_bytes": 52661485568,
  "upper_host_allocated_bytes": 1612779520, "upper_used_bytes": 85524480, "uptime_secs": 148.366, "vcpu_time_ns": 107596943083}]
JSON`)
	got, err := r.Metrics(context.Background())
	m := got["hermes-lab"]
	if err != nil || len(got) != 1 || m.CPUs != 4 || m.CPU < 0.026 || m.CPU > 0.027 || m.MemoryLimit != 6442450944 ||
		m.MemoryUsed != 6442450944-5451915264 || m.DiskUsed != 85524480 || m.DiskSize != 85524480+52661485568 || m.Uptime != 148366*time.Millisecond {
		t.Fatalf("%+v, %v", got, err)
	}
}

// Part of what msb reports comes from the VM, so no figure passes its limit and a figure msb
// left out stays unknown (a size of zero), never a made up zero in use.
func TestMetricsBoundsWhatAVMReports(t *testing.T) {
	r := fakeMsb(t, `echo '[
 {"name":"over","cpu_percent":99999,"cpus":2,"memory_bytes":900,"memory_available_bytes":5000,"memory_limit_bytes":1000,"uptime_secs":-5},
 {"name":"bare","cpu_percent":-3,"cpus":-1},
 {"name":"more","cpus":9223372036854775807,"cpu_percent":50,"memory_bytes":5000,"memory_limit_bytes":1000,
  "upper_used_bytes":2251799813685248,"upper_free_bytes":1,"uptime_secs":1e12},
 {"name":"","cpu_percent":1,"cpus":1}]'`)
	got, err := r.Metrics(context.Background())
	if err != nil || len(got) != 3 {
		t.Fatalf("%+v, %v", got, err)
	}
	if m := got["more"]; m.CPUs != 4096 || m.CPU != 0.5 || m.MemoryUsed != 1000 || m.DiskSize != 0 || m.Uptime != 0 {
		t.Errorf("more: %+v", m)
	}
	if m := got["over"]; m.CPU != 4 || m.MemoryUsed != 900 || m.MemoryLimit != 1000 || m.DiskSize != 0 || m.Uptime != 0 {
		t.Errorf("over: %+v", m)
	}
	if m := got["bare"]; m != (Metrics{}) {
		t.Errorf("bare: %+v", m)
	}
	for name, body := range map[string]string{"not an array": `echo '{}'`, "null": `echo null`, "failing": `exit 1`, "nonsense": `echo no`} {
		if _, err := fakeMsb(t, body).Metrics(context.Background()); err == nil {
			t.Errorf("%s: read as metrics", name)
		}
	}
	if got, err := fakeMsb(t, `echo '[]'`).Metrics(context.Background()); err != nil || len(got) != 0 {
		t.Errorf("no running VM: %v %v", got, err)
	}
}
