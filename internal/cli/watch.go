package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"

	"github.com/starknet-innovation/troupe/internal/config"
	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/watch"
)

var watchHelp = help.Render(help.Command{
	Summary: "Watch this machine's agents live, on a full screen: each one's kit, state, CPU, memory and disks.",
	Usage:   []string{"watch [flags]"},
	Flags:   []help.Flag{{Name: "interval", Value: "SECONDS", Desc: "How often the figures are read again, 1 to 60.", Default: "2"}},
	Notes:   watchNotes(),
})

func watchNotes() []string {
	notes := []string{
		"q quits; up and down scroll when the rows do not fit. It only shows: nothing in it changes an agent.",
		"It reads troupe's records, msb's list and metrics, the Docker disks' files and systemd: nothing runs in a VM.",
		"~ marks an estimate: a Docker disk's file, which stays as large as the most the disk has held.",
	}
	if devBuild {
		notes = append(notes, "This dev build adds the VMs that are no agents (Labs), temperatures, failed systemd units, a newer microsandbox and the kits the watch-kits setting names; it asks the registry and GitHub when it opens, then hourly.")
	}
	return append(notes, "It needs a terminal (over SSH: ssh -t HOST troupe watch); troupe list prints once.")
}

// watchMore is what a build adds to a frame.
type watchMore struct {
	// newer reports that a newer version of the kit an agent was made from is published.
	newer func(rec registry.Record) bool
	// add completes a frame; agents are the machine's: their states by the name msb knows them by.
	add func(ctx context.Context, s *watch.Snapshot, agents map[string]string, vms vmList, metrics map[string]msb.Metrics)
	// done is closed when what start began has ended, its commands with it.
	done <-chan struct{}
}

// startWatchMore starts what the build adds, until ctx ends. A release adds nothing: nil.
var startWatchMore func(ctx context.Context) *watchMore

func watchCommand(e env, args []string) int {
	if helpRequested(args) {
		fmt.Fprint(e.out, watchHelp)
		return 0
	}
	seconds := 2
	rest, code, ok := subcommand(e, "watch", watchHelp, args, func(set *flag.FlagSet) {
		set.IntVar(&seconds, "interval", seconds, "seconds between reads")
	})
	if !ok {
		return code
	}
	if len(rest) != 0 {
		return usageError(e, watchHelp, "watch takes no arguments")
	}
	if seconds < 1 || seconds > 60 {
		return usageError(e, watchHelp, "--interval is 1 to 60 seconds")
	}
	out, isFile := e.out.(*os.File)
	if !isFile || !term.IsTerminal(out.Fd()) || !term.IsTerminal(os.Stdin.Fd()) {
		fmt.Fprintln(e.err, "troupe: watch needs a terminal (over SSH: ssh -t HOST troupe watch). troupe list and troupe show print once.")
		return 2
	}
	ctx, stop := context.WithCancel(e.ctx)
	defer stop()
	var more *watchMore
	if startWatchMore != nil {
		more = startWatchMore(ctx)
	}
	source := func(ctx context.Context) watch.Snapshot { return e.snapshot(ctx, more) }
	model := watch.New(ctx, source, time.Duration(seconds)*time.Second)
	_, err := tea.NewProgram(model, tea.WithContext(e.ctx), tea.WithOutput(out)).Run()
	// What still reads is told to stop, and given a moment to: troupe leaves no command behind.
	stop()
	if more != nil {
		select {
		case <-more.done:
		case <-time.After(2 * time.Second):
		}
	}
	// Ending it (q, Ctrl+C, a signal) is how it is meant to end; a panic in it is not, though
	// Bubble Tea reports that as a kill too.
	if errors.Is(err, tea.ErrProgramPanic) {
		return fail(e, err)
	}
	if err != nil && !errors.Is(err, tea.ErrProgramKilled) && !errors.Is(err, tea.ErrInterrupted) && e.ctx.Err() == nil {
		return fail(e, err)
	}
	return 0
}

// snapshot is what watch draws: every agent, the running ones with what msb measures of their
// VMs, how much of the machine's CPUs, memory and disk is in use, and what more adds (nil:
// nothing). It asks msb for its list and its metrics only, with no log (it runs every few
// seconds), and a read that fails leaves its part unknown instead of ending the screen.
func (e env) snapshot(ctx context.Context, more *watchMore) watch.Snapshot {
	e.ctx = ctx
	// The clock is the owner's, as the dates beside it are (the timezone setting).
	s := watch.Snapshot{At: time.Now()}
	if machine, err := config.LoadMachine(); err == nil {
		s.At = s.At.In(machine.Location())
	}
	s.Host, _ = os.Hostname()
	s.Host, _, _ = strings.Cut(s.Host, ".")
	paths := budgetPaths()
	host := budgetMeasure(paths)
	s.Machine.CPUBusy, s.Machine.CPUTotal = cpuTimes(statPath)
	// In use is what is not available: the kernel's file cache is given back when asked for.
	if available, ok := memoryAvailable(paths.Meminfo); ok && host.Memory > 0 && available <= uint64(host.Memory) {
		s.Machine.MemoryUsed, s.Machine.MemorySize = uint64(host.Memory)-available, uint64(host.Memory)
	}
	// As df counts it: in use, of what is in use or free to a user. Root's reserve is in neither.
	if host.DiskUsed >= 0 && host.DiskFree >= 0 && host.DiskUsed+host.DiskFree > 0 {
		s.Machine.DiskUsed, s.Machine.DiskSize = uint64(host.DiskUsed), uint64(host.DiskUsed+host.DiskFree)
	}
	reg := e.registry()
	names, err := listed(reg)
	if err != nil {
		s.Unlisted = err.Error()
	}
	if len(names) == 0 && more == nil {
		return s
	}
	states := map[string]string{}
	vms := e.vms()
	var metrics map[string]msb.Metrics
	if vms.err == nil { // else msb is not there, or not answering: no second call
		metrics, _ = msb.Runner{Log: os.DevNull}.Metrics(ctx)
	}
	for _, name := range names {
		r := row(reg, vms, name)
		states[name] = r.State
		if r.State == stateDamaged {
			s.Agents = append(s.Agents, watch.Agent{Name: name, State: r.State, Reason: r.Error})
			continue
		}
		a := watch.Agent{Name: r.DisplayName, State: r.State, Type: r.Type, Version: r.Version, Live: live(name, vms, metrics)}
		if a.Live != nil && r.DockerGiB > 0 {
			a.Live.Docker = true
			if used, _, found := dockerDisk(name); found == 1 {
				a.Live.DockerSize = uint64(r.DockerGiB) << 30
				a.Live.DockerUsed = min(used, a.Live.DockerSize)
			}
		}
		if more != nil {
			a.Newer = more.newer(registry.Record{Reference: r.Kit, Type: r.Type, Version: r.Version})
		}
		s.Agents = append(s.Agents, a)
	}
	byName(s.Agents)
	if more != nil {
		more.add(ctx, &s, states, vms, metrics)
	}
	return s
}

// live is what msb measures of a running VM, whatever its unit says; nil when it has no figures.
func live(name string, vms vmList, metrics map[string]msb.Metrics) *watch.Live {
	m, ok := metrics[name]
	if !ok || vms.listed[name].Status != "running" {
		return nil
	}
	return &watch.Live{CPU: m.CPU, CPUs: m.CPUs, MemoryUsed: m.MemoryUsed, MemoryLimit: m.MemoryLimit,
		DiskUsed: m.DiskUsed, DiskSize: m.DiskSize, Uptime: m.Uptime}
}

// byName sorts rows as a reader looks for them, so none moves when its state changes.
func byName(rows []watch.Agent) {
	sort.SliceStable(rows, func(i, j int) bool { return strings.ToLower(rows[i].Name) < strings.ToLower(rows[j].Name) })
}

// dockerDisk is what the file of a VM's Docker disk takes on this machine and how long it is.
// msb reports only the root disk, and asking the VM would mean running something in it. The
// file is sparse, so what it takes is about the most the disk has held: what Docker
// deletes does not make it smaller (measured on msb 0.8.5: 4.4 GiB after 4.3 GiB of images were
// pulled, and still after all were deleted). msb names the file's folder
// after a hash of the mount, so found counts the disks there are: with another number than one,
// which is Docker's is not known.
func dockerDisk(name string) (used, size uint64, found int) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return 0, 0, 0
	}
	volumes := filepath.Join(msb.Home(), "sandboxes", name, "owned-volumes")
	entries, _ := os.ReadDir(volumes)
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(volumes, entry.Name(), "disk.raw"))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		found++
		used, size = uint64(stat.Blocks)*512, uint64(info.Size())
	}
	return used, size, found
}

// statPath is where the kernel counts the CPUs' time; tests replace it.
var statPath = "/proc/stat"

// cpuTimes is the time all the machine's CPUs spent busy and in all, since boot, in the kernel's
// ticks: the first line of /proc/stat, "cpu user nice system idle iowait irq softirq steal ..."
// (the guest times after them are already in user and nice). Zeros when it cannot be read.
func cpuTimes(path string) (busy, total uint64) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0
	}
	first, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(first)
	if len(fields) < 9 || fields[0] != "cpu" {
		return 0, 0
	}
	var times [8]uint64
	for i := range times {
		if times[i], err = strconv.ParseUint(fields[i+1], 10, 64); err != nil || times[i] > 1<<56 {
			return 0, 0
		}
		total += times[i]
	}
	return total - times[3] - times[4], total
}

// memoryAvailable is the machine's MemAvailable in bytes, and whether it could be read: a
// machine out of memory reports zero, which is not the same as no answer.
func memoryAvailable(meminfo string) (uint64, bool) {
	file, err := os.Open(meminfo)
	if err != nil {
		return 0, false
	}
	defer file.Close()
	for scanner := bufio.NewScanner(file); scanner.Scan(); {
		if fields := strings.Fields(scanner.Text()); len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kb, err := strconv.ParseUint(fields[1], 10, 54)
			return kb << 10, err == nil
		}
	}
	return 0, false
}
