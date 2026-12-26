//go:build dev

package cli

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/starknet-innovation/troupe/internal/agent"
	"github.com/starknet-innovation/troupe/internal/config"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/published"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/watch"
)

// The dev build's watch adds what a maintainer follows: the Labs, the published kits against the
// newest Hermes, microsandbox against its upstream, failed units and temperatures.
func init() { startWatchMore = watchUpstream }

// Where the newest releases are, and the kernel's sensors; tests replace them.
var (
	hermesReleases       = "https://github.com/NousResearch/hermes-agent/releases"
	microsandboxReleases = "https://github.com/superradcompany/microsandbox/releases"
	sensors              = "/sys/class/hwmon"
)

// How long after one reading of the registry and GitHub the next one comes: after a whole one,
// and after one with a failure. Tests shorten them.
var (
	upstreamEvery = time.Hour
	upstreamRetry = 5 * time.Minute
)

// upstream is what the registry and GitHub last said. They are slow and seldom change, so they
// are read beside the screen, never in a frame. A failed read keeps what was known.
type upstream struct {
	registry string
	kits     []string
	problem  string // why the settings could not be read

	mu           sync.Mutex
	published    map[string]published.Image // by kit type
	hermes       string
	microsandbox string
	at           map[string]time.Time // when each thing was last read
	failed       []string             // what the last reading could not read

	// labs is the last list msb gave, nil before the first; only add, called one at a time, uses it.
	labs []watch.Agent
}

func watchUpstream(ctx context.Context) *watchMore {
	u := &upstream{published: map[string]published.Image{}, at: map[string]time.Time{}}
	machine, err := config.LoadMachine()
	if err == nil {
		u.registry = machine.Registry
		u.kits, err = config.WatchKits()
	}
	if err != nil {
		u.problem = "troupe's settings cannot be read: " + err.Error()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		u.follow(ctx)
	}()
	return &watchMore{newer: u.newer, add: u.add, done: done}
}

func (u *upstream) follow(ctx context.Context) {
	for ctx.Err() == nil {
		wait := upstreamEvery
		if !u.refresh(ctx) {
			wait = upstreamRetry
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// refresh reads everything once, all at the same time, and reports whether all of it was read.
func (u *upstream) refresh(ctx context.Context) bool {
	var all sync.WaitGroup
	var asked []string
	unread := map[string]bool{}
	// keep runs one read and stores its answer.
	keep := func(what string, read func() (store func(), err error)) {
		asked = append(asked, what)
		all.Go(func() {
			store, err := read()
			u.mu.Lock()
			defer u.mu.Unlock()
			if err != nil {
				unread[what] = true
				return
			}
			store()
			u.at[what] = time.Now()
		})
	}
	for _, kit := range u.kits {
		keep(kit, func() (func(), error) {
			img, err := published.Docker{Log: io.Discard}.Latest(ctx, u.registry+"/"+kit)
			return func() { u.published[kit] = img }, err
		})
	}
	if len(u.kits) > 0 {
		keep("latest Hermes", func() (func(), error) {
			version, err := latestRelease(ctx, hermesReleases)
			return func() { u.hermes = version }, err
		})
	}
	keep("latest microsandbox", func() (func(), error) {
		version, err := latestRelease(ctx, microsandboxReleases)
		return func() { u.microsandbox = version }, err
	})
	all.Wait()
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failed = slices.DeleteFunc(asked, func(what string) bool { return !unread[what] })
	return len(u.failed) == 0
}

// isNewer is false too when either version is unknown.
func isNewer(latest, current string) bool {
	order, err := published.Compare(latest, current)
	return err == nil && order > 0
}

func (u *upstream) newer(rec registry.Record) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	img, known := u.published[rec.Type]
	// A kit of the same name in another registry is another kit.
	return known && rec.Reference == u.registry+"/"+rec.Type+":"+rec.Version && isNewer(img.Version, rec.Version)
}

func (u *upstream) add(ctx context.Context, s *watch.Snapshot, agents map[string]string, vms vmList, metrics map[string]msb.Metrics) {
	if vms.err == nil && s.Unlisted == "" {
		u.labs = labs(agents, vms, metrics)
	} else { // the Labs did not go away, and what is a Lab is not known: the rows stay
		for i := range u.labs {
			u.labs[i].State, u.labs[i].Live = stateUnknown, nil
		}
	}
	s.Labs = slices.Clone(u.labs)
	s.Machine.CPUTemp, s.Machine.NVMeTemp = temperatures()
	s.Notices = append(s.Notices, failedUnits(ctx, agents)...)
	if vms.err != nil {
		s.Notices = append(s.Notices, "the VMs cannot be listed: "+vms.err.Error())
	}
	if u.problem != "" {
		s.Notices = append(s.Notices, u.problem)
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if isNewer(u.microsandbox, msb.Version) {
		s.Notices = append(s.Notices, "microsandbox "+msb.Version+" → "+u.microsandbox)
	}
	s.LatestHermes = u.hermes
	for _, kit := range u.kits {
		img := u.published[kit]
		s.Kits = append(s.Kits, watch.Kit{Name: kit, Version: img.Version, Hermes: img.Hermes, Newer: isNewer(u.hermes, img.Hermes)})
	}
	s.Notices = append(s.Notices, u.unread(s.At.Location())...)
}

// unread says what the last reading could not read. What an earlier one did read is still on
// the screen, so without this line it would pass for up to date.
func (u *upstream) unread(zone *time.Location) []string {
	var never, old, lines []string
	var since time.Time
	for _, what := range u.failed {
		at, known := u.at[what]
		if !known {
			never = append(never, what)
			continue
		}
		old = append(old, what)
		if since.IsZero() || at.Before(since) {
			since = at
		}
	}
	if len(old) > 0 {
		lines = append(lines, "not read again since "+since.In(zone).Format("Jan 2 15:04")+": "+strings.Join(old, ", "))
	}
	if len(never) > 0 {
		lines = append(lines, "could not be read: "+strings.Join(never, ", "))
	}
	return lines
}

// labs are the VMs that are no agents of troupe's.
func labs(agents map[string]string, vms vmList, metrics map[string]msb.Metrics) []watch.Agent {
	found := []watch.Agent{}
	// In the VMs' own order first: two may be shown by one name, and must not trade places.
	for _, name := range slices.Sorted(maps.Keys(vms.listed)) {
		if _, agent := agents[name]; agent {
			continue
		}
		vm := vms.listed[name]
		lab := watch.Agent{Name: labName(name), State: vm.Status, Live: live(name, vms, metrics)}
		lab.Type, lab.Version = imageKit(vm.Image)
		if lab.Live != nil {
			// Nothing records a Lab's sizes: the disk's file is as long as the disk.
			used, size, disks := dockerDisk(name)
			lab.Live.Docker = disks > 0
			if disks == 1 {
				lab.Live.DockerUsed, lab.Live.DockerSize = min(used, size), size
			}
		}
		found = append(found, lab)
	}
	byName(found)
	return found
}

var labVM = regexp.MustCompile(`^([a-z][a-z0-9-]*)-lab(?:-([0-9]+))?$`)

// labName is a Lab's name as the lab command takes it: coder-lab is coder, and coder-lab-2, its
// second instance, coder 2. Any other VM keeps its name.
func labName(vm string) string {
	m := labVM.FindStringSubmatch(vm)
	switch {
	case m == nil:
		return vm
	case m[2] != "":
		return m[1] + " " + m[2]
	}
	return m[1]
}

// imageKit is the kit and version an image reference names: its last part and its tag.
func imageKit(reference string) (kit, version string) {
	reference, _, _ = strings.Cut(reference, "@")
	kit, version, _ = strings.Cut(reference[strings.LastIndex(reference, "/")+1:], ":")
	return kit, version
}

// failedUnits is a line for each failed systemd unit, but for an agent's whose row already says
// it: a damaged agent's row, or one without a VM, says something else.
func failedUnits(ctx context.Context, agents map[string]string) []string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "list-units", "--failed", "--no-pager", "--output=json")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	var units []struct {
		Unit string `json:"unit"`
	}
	if err != nil || json.Unmarshal(out, &units) != nil {
		return []string{"systemd's failed units could not be read"}
	}
	var lines []string
	for _, u := range units {
		name, own := strings.CutPrefix(strings.TrimSuffix(u.Unit, ".service"), agent.UnitPrefix)
		if !own || agents[name] != stateFailed {
			lines = append(lines, u.Unit+" failed")
		}
	}
	slices.Sort(lines)
	return lines
}

// temperatures are the hottest CPU and NVMe sensors the kernel publishes; a machine without
// them (a cloud host) has none.
func temperatures() (cpu, nvme watch.Temp) {
	chips, _ := os.ReadDir(sensors)
	for _, chip := range chips {
		folder := filepath.Join(sensors, chip.Name())
		name, _ := os.ReadFile(filepath.Join(folder, "name"))
		var into *watch.Temp
		switch strings.TrimSpace(string(name)) {
		case "k10temp", "coretemp": // AMD's and Intel's
			into = &cpu
		case "nvme":
			into = &nvme
		default:
			continue
		}
		// The first sensor is the whole package's, or the drive's composite one.
		if t := (watch.Temp{C: degrees(folder, "temp1_input"), Warn: degrees(folder, "temp1_max")}); t.C > into.C {
			*into = t
		}
	}
	return cpu, nvme
}

// degrees is a sensor's file in degrees; zero when it is absent or says something no device
// reaches (a drive without a limit declares one of thousands).
func degrees(folder, file string) float64 {
	text, err := os.ReadFile(filepath.Join(folder, file))
	if err != nil {
		return 0
	}
	milli, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil || milli <= 0 || milli > 150_000 {
		return 0
	}
	return float64(milli) / 1000
}
