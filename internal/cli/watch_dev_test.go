//go:build dev

package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/starknet-innovation/troupe/internal/config"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/published"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/watch"
)

// devMachine is a machine with jane (a hermes 1.2.0), a stopped Lab, a running one and a VM that
// is neither, three kits to follow of which the registry holds two, and a fake GitHub that says
// 0.23.0 for Hermes and latest for microsandbox ("": no answer).
func devMachine(t *testing.T, latest *string) (h, bin string) {
	h, bin = home(t)
	publishedAgent(t, h)
	os.WriteFile(filepath.Join(bin, "ls.json"), []byte(`[
 {"name":"jane","created_at":"2026-01-02T03:04:05Z","status":"Running","image":"registry.example/kits/hermes:1.2.0"},
 {"name":"writer-lab-2","created_at":"2026-01-02T03:04:06Z","status":"Running","image":"local/writer:2.0.0"},
 {"name":"writer-lab","created_at":"2026-01-02T03:04:07Z","status":"Stopped","image":"local/writer:2.0.0"},
 {"name":"Scratch","created_at":"2026-01-02T03:04:08Z","status":"Stopped","image":"registry.example:5000/debian@sha256:00"}]`), 0o644)
	os.WriteFile(filepath.Join(bin, "metrics.json"), []byte(`[{"name":"writer-lab-2","cpu_percent":50,"cpus":4,"memory_limit_bytes":9}]`), 0o644)
	os.WriteFile(filepath.Join(bin, "systemctl"), []byte(`#!/bin/sh
case "$*" in
  "list-units --failed"*) cat "`+bin+`/failed.json" ;;
  *) echo ActiveState=failed; echo SubState=failed ;;
esac
`), 0o755)
	os.WriteFile(filepath.Join(bin, "failed.json"), []byte(`[{"unit":"hermes-vm@jane.service"},{"unit":"hermes-vm@gone.service"},{"unit":"backup.service"}]`), 0o644)
	os.WriteFile(filepath.Join(bin, "docker"), []byte(`#!/bin/sh
case "$4" in
  */hermes:latest) echo '{"org.opencontainers.image.version":"1.3.0","org.host.hermes.version":"0.23.0"}' ;;
  */writer:latest) echo '{"org.opencontainers.image.version":"2.0.0","org.host.hermes.version":"0.22.2"}' ;;
  *) echo "$4: not found" >&2; exit 1 ;;
esac
`), 0o755)
	for key, value := range map[string]string{"registry": "registry.example/kits", "watch-kits": "hermes,writer,lost"} {
		if err := config.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version := "0.23.0"
		if strings.HasPrefix(r.URL.Path, "/microsandbox/") {
			version = *latest
		}
		if version == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Location", "https://github.example/o/r/releases/tag/v"+version)
		w.WriteHeader(http.StatusFound)
	}))
	saved := []string{hermesReleases, microsandboxReleases, sensors}
	hermesReleases, microsandboxReleases, sensors = server.URL+"/hermes/releases", server.URL+"/microsandbox/releases", filepath.Join(h, "hwmon")
	t.Cleanup(func() {
		server.Close()
		hermesReleases, microsandboxReleases, sensors = saved[0], saved[1], saved[2]
	})
	return h, bin
}

// follower is what watch starts, without its clock.
func follower(kits ...string) (*upstream, *watchMore) {
	u := &upstream{registry: "registry.example/kits", kits: kits, published: map[string]published.Image{}, at: map[string]time.Time{}}
	return u, &watchMore{newer: u.newer, add: u.add}
}

func frame(more *watchMore) watch.Snapshot {
	return env{ctx: context.Background()}.snapshot(context.Background(), more)
}

// The dev build's frame: the VMs that are no agents under the names the lab command takes, the
// kits against the newest Hermes, an agent behind its kit, and the problems no row says. The
// registry and GitHub are asked beside the frame, never in it, and msb only for its two lists.
func TestTheDevFrame(t *testing.T) {
	latest := "99.0.0"
	h, bin := devMachine(t, &latest)
	diskFile(t, h, "writer-lab-2", "aaaa", 4<<30)
	u, more := follower("hermes", "writer", "lost")

	// Before the first reading ends nothing is known, which is no problem to report.
	s := frame(more)
	units := []string{"backup.service failed", "hermes-vm@gone.service failed"}
	if !reflect.DeepEqual(s.Notices, units) || len(s.Kits) != 3 || s.Kits[0] != (watch.Kit{Name: "hermes"}) || s.LatestHermes != "" || s.Agents[0].Newer {
		t.Fatalf("%+v", s)
	}

	if u.refresh(context.Background()) {
		t.Error("a kit the registry does not hold read as a whole reading")
	}
	s = frame(more)
	var names []string
	for _, lab := range s.Labs {
		names = append(names, lab.Name+"|"+lab.State+"|"+lab.Type+"|"+lab.Version)
	}
	if got := strings.Join(names, " "); got != "Scratch|stopped|debian| writer|stopped|writer|2.0.0 writer 2|running|writer|2.0.0" {
		t.Errorf("Labs: %s", got)
	}
	if l := s.Labs[2].Live; l == nil || l.CPU != 0.5 || !l.Docker || l.DockerSize != 4<<30 || l.DockerUsed != 1<<20 {
		t.Errorf("%+v", l)
	}
	if want := []watch.Kit{{Name: "hermes", Version: "1.3.0", Hermes: "0.23.0"}, {Name: "writer", Version: "2.0.0", Hermes: "0.22.2", Newer: true}, {Name: "lost"}}; !reflect.DeepEqual(s.Kits, want) {
		t.Errorf("%+v", s.Kits)
	}
	if s.LatestHermes != "0.23.0" || len(s.Agents) != 1 || !s.Agents[0].Newer {
		t.Errorf("%q %+v", s.LatestHermes, s.Agents)
	}
	if want := append(units, "microsandbox "+msb.Version+" → 99.0.0", "could not be read: lost"); !reflect.DeepEqual(s.Notices, want) {
		t.Errorf("%q", s.Notices)
	}
	if calls := msbCalls(bin); calls != strings.Repeat("msb ls --format json\nmsb metrics --format json\n", 2) {
		t.Errorf("msb calls:\n%s", calls)
	}

	// A list msb could not give takes no Lab off the screen.
	os.WriteFile(filepath.Join(bin, "fail-ls"), nil, 0o644)
	s = frame(more)
	if len(s.Labs) != 3 || s.Labs[2].State != "unknown" || s.Labs[2].Live != nil {
		t.Errorf("%+v", s.Labs)
	}
	// Jane's unit failed, and with no list her row says "unknown" instead: the notice does.
	if s.Agents[0].State != "unknown" || !slices.Contains(s.Notices, "hermes-vm@jane.service failed") {
		t.Errorf("%+v %q", s.Agents, s.Notices)
	}
	// Before msb's first list there are no Labs to say "none" of.
	if _, more := follower(); frame(more).Labs != nil {
		t.Error("Labs, though none was ever listed")
	}
	os.Remove(filepath.Join(bin, "fail-ls"))

	// Agents that cannot be listed are not Labs.
	agents := filepath.Join(config.DataDir(), "agents")
	os.Rename(agents, agents+".kept")
	os.WriteFile(agents, nil, 0o600)
	if s := frame(more); s.Unlisted == "" || len(s.Agents) != 0 || len(s.Labs) != 3 {
		t.Errorf("%q %+v", s.Unlisted, s.Labs)
	}
}

// Two VMs shown by one name keep their order from frame to frame.
func TestLabsOfOneNameKeepTheirPlace(t *testing.T) {
	vms := vmList{listed: map[string]msb.Record{"writer": {Image: "local/writer:1.0.0"}, "writer-lab": {Image: "local/writer:2.0.0"}, "Writer": {Image: "local/writer:3.0.0"}}}
	for range 100 {
		found := labs(nil, vms, nil)
		if found[0].Version+found[1].Version+found[2].Version != "3.0.01.0.02.0.0" {
			t.Fatalf("%+v", found)
		}
	}
}

// What was read is kept when a later read fails, with how old it is, and what never was is said
// to be unread: a silence would pass for up to date.
func TestAFailedUpstreamRead(t *testing.T) {
	latest := ""
	_, bin := devMachine(t, &latest)
	os.WriteFile(filepath.Join(bin, "failed.json"), []byte(`[]`), 0o644)
	u, more := follower()
	if u.refresh(context.Background()) {
		t.Error("read as whole")
	}
	s := frame(more)
	if want := []string{"could not be read: latest microsandbox"}; !reflect.DeepEqual(s.Notices, want) || s.Kits != nil {
		t.Errorf("%q %v", s.Notices, s.Kits)
	}
	latest = msb.Version
	if !u.refresh(context.Background()) {
		t.Error("not read whole")
	}
	latest = ""
	u.refresh(context.Background())
	u.at["latest microsandbox"] = time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	if err := config.Set("timezone", "UTC"); err != nil {
		t.Fatal(err)
	}
	if s := frame(more); !reflect.DeepEqual(s.Notices, []string{"not read again since Jan 2 03:04: latest microsandbox"}) || u.microsandbox != msb.Version {
		t.Errorf("%q", s.Notices)
	}
	latest = msb.Version
	u.refresh(context.Background())
	if s := frame(more); len(s.Notices) != 0 {
		t.Errorf("read again: %q", s.Notices)
	}
	os.WriteFile(filepath.Join(bin, "failed.json"), []byte(`nonsense`), 0o644)
	if s := frame(more); !reflect.DeepEqual(s.Notices, []string{"systemd's failed units could not be read"}) {
		t.Errorf("%q", s.Notices)
	}
}

// The reader watch starts reads the settings and works beside the frames. It comes back soon
// after a failure, not in an hour, and ends with the screen, also while it waits.
func TestTheUpstreamReader(t *testing.T) {
	latest := msb.Version
	h, bin := devMachine(t, &latest)
	every, retry := upstreamEvery, upstreamRetry
	t.Cleanup(func() { upstreamEvery, upstreamRetry = every, retry })
	upstreamRetry = time.Millisecond
	docker, _ := os.ReadFile(filepath.Join(bin, "docker"))
	os.WriteFile(filepath.Join(bin, "docker"), []byte(strings.Replace(string(docker), "\n", "\necho x >> "+h+"/asked\n", 1)), 0o755)
	wait := func(what string, done func() bool) {
		t.Helper()
		for start := time.Now(); !done(); time.Sleep(5 * time.Millisecond) {
			if time.Since(start) > 20*time.Second {
				t.Fatal(what)
			}
		}
	}
	ended := func(more *watchMore) func() bool {
		return func() bool {
			select {
			case <-more.done:
				return true
			default:
				return false
			}
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	more := startWatchMore(ctx)
	wait("nothing was read", func() bool { return frame(more).LatestHermes != "" })
	// One of the three kits is never there, so each reading fails: the next ones ask again.
	wait("not asked again after a failure", func() bool { asked, _ := os.ReadFile(h + "/asked"); return len(asked) > 2*6 })
	stop()
	wait("still reading after the screen ended", ended(more))

	config.Set("watch-kits", "hermes")
	ctx, stop = context.WithCancel(context.Background())
	more = startWatchMore(ctx)
	wait("nothing was read", func() bool { return frame(more).LatestHermes != "" })
	time.Sleep(20 * time.Millisecond) // into its hour's wait
	stop()
	wait("still waiting after the screen ended", ended(more))

	// Settings it cannot read are a problem to show.
	os.WriteFile(config.MachinePath(), []byte("nonsense"), 0o600)
	ctx, stop = context.WithCancel(context.Background())
	defer stop()
	if s := frame(startWatchMore(ctx)); !slices.ContainsFunc(s.Notices, func(n string) bool { return strings.HasPrefix(n, "troupe's settings cannot be read: ") }) {
		t.Errorf("%q", s.Notices)
	}
}

// The same kit name in another registry is another kit, and an agent at the newest is not behind.
func TestNewerIsOfTheSameKit(t *testing.T) {
	u, _ := follower("hermes")
	u.published["hermes"] = published.Image{Version: "1.3.0"}
	for reference, want := range map[string]bool{"registry.example/kits/hermes:1.2.0": true, "registry.example/kits/hermes:1.3.0": false,
		"elsewhere.example/kits/hermes:1.2.0": false} {
		if got := u.newer(registry.Record{Reference: reference, Type: "hermes", Version: reference[strings.LastIndex(reference, ":")+1:]}); got != want {
			t.Errorf("%s: %v", reference, got)
		}
	}
}

func TestTemperatures(t *testing.T) {
	saved := sensors
	t.Cleanup(func() { sensors = saved })
	sensors = t.TempDir()
	if cpu, nvme := temperatures(); cpu != (watch.Temp{}) || nvme != (watch.Temp{}) {
		t.Fatalf("a machine without sensors: %v %v", cpu, nvme)
	}
	for file, text := range map[string]string{
		"hwmon0/name": "acpitz", "hwmon0/temp1_input": "99000",
		"hwmon1/name": "nvme", "hwmon1/temp1_input": "31850", "hwmon1/temp1_max": "74850",
		"hwmon2/name": "nvme", "hwmon2/temp1_input": "40000", "hwmon2/temp1_max": "65261850", // no limit
		"hwmon3/name": "k10temp", "hwmon3/temp1_input": "31375",
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(sensors, file)), 0o755)
		os.WriteFile(filepath.Join(sensors, file), []byte(text+"\n"), 0o644)
	}
	if cpu, nvme := temperatures(); cpu != (watch.Temp{C: 31.375}) || nvme != (watch.Temp{C: 40}) {
		t.Fatalf("%v %v", cpu, nvme)
	}
	os.WriteFile(filepath.Join(sensors, "hwmon1/temp1_input"), []byte("80000\n"), 0o644)
	if _, nvme := temperatures(); nvme != (watch.Temp{C: 80, Warn: 74.85}) {
		t.Fatalf("%v", nvme)
	}
}
