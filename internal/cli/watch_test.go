package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/budget"
	"github.com/starknet-innovation/troupe/internal/watch"
)

// watch draws a screen, so it refuses anything but a terminal, before it reads anything, and
// says what prints once instead.
func TestWatchNeedsATerminal(t *testing.T) {
	h, bin := home(t)
	publishedAgent(t, h)
	code, out, errs := run("watch")
	if code != 2 || out != "" || !strings.Contains(errs, "watch needs a terminal") || !strings.Contains(errs, "troupe list") || msbCalls(bin) != "" {
		t.Fatalf("exit %d: %s%s\n%s", code, out, errs, msbCalls(bin))
	}
	for _, args := range [][]string{{"watch", "--interval", "0"}, {"watch", "--interval", "61"}, {"watch", "extra"}} {
		if code, _, errs := run(args...); code != 2 || !strings.Contains(errs, "Usage:") {
			t.Errorf("%v: exit %d: %s", args, code, errs)
		}
	}
}

// What watch draws comes from troupe's records, msb's list and metrics and systemd: no inspect
// (it prints a VM's environment), nothing in a VM, no sudo, no log. A running agent carries
// msb's figures; a VM msb measures that is no agent of troupe's is left out; a damaged agent is
// kept with its reason.
func TestWatchSnapshot(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	vm(bin, "Running")
	unit(t, bin, "active/running", "enabled")
	os.WriteFile(filepath.Join(bin, "metrics.json"), []byte(`[
 {"name":"jane","cpu_percent":150,"cpus":4,"memory_bytes":1,"memory_available_bytes":4294967296,"memory_limit_bytes":6442450944,
  "upper_used_bytes":1073741824,"upper_free_bytes":52613349376,"uptime_secs":90.5,"state":"running"},
 {"name":"somebody-elses-vm","cpu_percent":1,"cpus":1,"memory_limit_bytes":1,"state":"running"}]`), 0o644)
	agents := filepath.Dir(folder)
	os.MkdirAll(filepath.Join(agents, "broken"), 0o700)
	os.WriteFile(filepath.Join(agents, "broken/agent.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(h, "meminfo"), []byte("MemTotal: 8192 kB\nMemAvailable:   2048 kB\n"), 0o644)
	os.WriteFile(filepath.Join(h, "stat"), []byte("cpu  1000 20 300 40000 500 6 70 8 900 10\ncpu0 1 1 1 1 1 1 1 1 1 1\ncpu1 1 1 1 1 1 1 1 1 1 1\nintr 5\n"), 0o644)
	paths, measure, stat := budgetPaths, budgetMeasure, statPath
	t.Cleanup(func() { budgetPaths, budgetMeasure, statPath = paths, measure, stat })
	budgetPaths = func() budget.Paths { return budget.Paths{Meminfo: filepath.Join(h, "meminfo"), Home: h} }
	disk := [2]int64{700, 250} // in use and free; root's reserve is the rest of the 1000
	budgetMeasure = func(p budget.Paths) budget.Host {
		host := budget.Measure(p)
		host.Cores, host.DiskSize, host.DiskUsed, host.DiskFree = 16, 1000, disk[0], disk[1]
		return host
	}
	statPath = filepath.Join(h, "stat")

	s := env{ctx: context.Background()}.snapshot(context.Background())
	if len(s.Agents) != 2 || s.Agents[0].Name != "broken" || s.Agents[0].State != "damaged" || s.Agents[0].Reason != "agent.json: malformed" {
		t.Fatalf("%+v", s.Agents)
	}
	// The CPUs are the kernel's count, not the runtime's 16; busy leaves out idle and iowait
	// and the guest times, which are in user and nice already.
	if want := (watch.Machine{Cores: 2, CPUBusy: 1000 + 20 + 300 + 6 + 70 + 8, CPUTotal: 1000 + 20 + 300 + 40000 + 500 + 6 + 70 + 8,
		MemoryUsed: 6144 << 10, MemorySize: 8192 << 10, DiskUsed: 700, DiskSize: 950}); s.Machine != want {
		t.Fatalf("%+v", s.Machine)
	}
	j := s.Agents[1]
	if j.Name != "jane" || j.Display != "Jane" || j.State != "running" || !j.AtBoot || j.Kit != "hermes 1.2.0" || j.Hermes != "0.22.2" ||
		j.CPUs != 4 || j.DockerGiB != 10 || strings.Join(j.Services, " ") != "model slack-bot" || strings.Join(j.NoKeys, " ") != "search" {
		t.Fatalf("%+v", j)
	}
	if l := j.Live; l == nil || l.CPU != 1.5 || l.CPUs != 4 || l.MemoryUsed != 2<<30 || l.MemoryLimit != 6<<30 || l.DiskUsed != 1<<30 ||
		l.DiskSize != 50<<30 || l.Uptime.Seconds() != 90.5 {
		t.Fatalf("%+v", j.Live)
	}
	if calls := msbCalls(bin); calls != "msb ls --format json\nmsb metrics --format json\n" {
		t.Fatalf("msb calls:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err == nil {
		t.Fatal("sudo was called")
	}
	if logs, _ := filepath.Glob(filepath.Join(h, ".local/state/troupe/*")); len(logs) != 0 {
		t.Fatalf("left %v", logs)
	}

	// msb's metrics unreadable, or a VM that is not running: the agent is shown without them.
	os.WriteFile(filepath.Join(bin, "metrics.json"), []byte("nonsense"), 0o644)
	if s := (env{ctx: context.Background()}).snapshot(context.Background()); len(s.Agents) != 2 || s.Agents[1].Live != nil || s.Agents[1].State != "running" {
		t.Fatalf("%+v", s.Agents)
	}
	os.WriteFile(filepath.Join(bin, "metrics.json"), []byte(`[{"name":"jane","cpu_percent":1,"cpus":4,"memory_limit_bytes":9}]`), 0o644)
	vm(bin, "Stopped")
	if s := (env{ctx: context.Background()}).snapshot(context.Background()); s.Agents[1].Live != nil {
		t.Fatalf("%+v", s.Agents[1])
	}
	// A machine out of memory has none available, which is all of it in use.
	machine := func() watch.Machine { return (env{ctx: context.Background()}).snapshot(context.Background()).Machine }
	os.WriteFile(filepath.Join(h, "meminfo"), []byte("MemTotal: 8192 kB\nMemAvailable: 0 kB\n"), 0o644)
	if c := machine(); c.MemoryUsed != 8192<<10 || c.MemorySize != 8192<<10 {
		t.Fatalf("%+v", c)
	}
	// A figure that cannot be read is unknown (a size of zero), never nothing in use.
	disk = [2]int64{0, 0}
	for _, meminfo := range []string{"MemTotal: 8192 kB\n", "MemTotal: 100 kB\nMemAvailable: 2048 kB\n", "MemAvailable: 2048 kB\n", "MemTotal: 8192 kB\nMemAvailable: x kB\n"} {
		os.WriteFile(filepath.Join(h, "meminfo"), []byte(meminfo), 0o644)
		if c := machine(); c.MemorySize != 0 || c.DiskSize != 0 {
			t.Fatalf("%q: %+v", meminfo, c)
		}
	}
	disk = [2]int64{-5, 100}
	if c := machine(); c.DiskSize != 0 {
		t.Fatalf("%+v", c)
	}
	for _, stat := range []string{"cpu  1 2 3\n", "cpu0 1 2 3 4 5 6 7 8 9 10\n", "cpu 1 2 3 4 5 6 7 x 9 10\n", "cpu 1 2 3 4 5 6 7 72057594037927937 9 10\n", ""} {
		os.WriteFile(filepath.Join(h, "stat"), []byte(stat), 0o644)
		if c := machine(); c.Cores != 0 || c.CPUTotal != 0 || c.CPUBusy != 0 {
			t.Fatalf("%q: %+v", stat, c)
		}
	}
	statPath = filepath.Join(h, "none")
	if c := machine(); c.CPUTotal != 0 {
		t.Fatalf("%+v", c)
	}
}
