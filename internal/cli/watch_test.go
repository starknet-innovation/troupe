package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	os.WriteFile(filepath.Join(h, "meminfo"), []byte("MemTotal: 100 kB\nMemAvailable:   2048 kB\n"), 0o644)

	s := env{ctx: context.Background()}.snapshot(context.Background())
	if len(s.Agents) != 2 || s.Agents[0].Name != "broken" || s.Agents[0].State != "damaged" || s.Agents[0].Reason != "agent.json: malformed" {
		t.Fatalf("%+v", s.Agents)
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
	if memoryAvailable(filepath.Join(h, "meminfo")) != 2048<<10 || memoryAvailable(filepath.Join(h, "none")) != 0 {
		t.Fatal("memoryAvailable")
	}
}
