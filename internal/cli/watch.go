package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"

	"github.com/starknet-innovation/troupe/internal/config"
	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/watch"
)

var watchHelp = help.Render(help.Command{
	Summary: "Watch this machine's agents live, on a full screen: each one's state, CPU, memory and disk.",
	Usage:   []string{"watch [flags]"},
	Flags:   []help.Flag{{Name: "interval", Value: "SECONDS", Desc: "How often the figures are read again, 1 to 60.", Default: "2"}},
	Notes: []string{
		"Up and down select an agent, q quits. It only shows: nothing in it changes an agent.",
		"It reads troupe's records, msb's list and metrics and systemd: nothing runs in a VM.",
		"It needs a terminal (over SSH: ssh -t HOST troupe watch); troupe list prints once.",
	},
})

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
	model := watch.New(e.ctx, e.snapshot, time.Duration(seconds)*time.Second)
	_, err := tea.NewProgram(model, tea.WithContext(e.ctx), tea.WithOutput(out)).Run()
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

// snapshot is what watch draws: every agent as show describes it, the running ones with what
// msb measures of their VMs, and how much of the machine's CPUs, memory and disk is in use. It asks msb for its list
// and its metrics only, with no log (it runs every few seconds), and a read that fails leaves
// its part unknown instead of ending the screen.
func (e env) snapshot(ctx context.Context) watch.Snapshot {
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
	s.Machine.Cores, s.Machine.CPUBusy, s.Machine.CPUTotal = cpuTimes(statPath)
	// In use is what is not available: the kernel's file cache is given back when asked for.
	if available, ok := memoryAvailable(paths.Meminfo); ok && host.Memory > 0 && available <= uint64(host.Memory) {
		s.Machine.MemoryUsed, s.Machine.MemorySize = uint64(host.Memory)-available, uint64(host.Memory)
	}
	// As df counts it: in use, of what is in use or free to a user. Root's reserve is in neither.
	if host.DiskUsed >= 0 && host.DiskFree >= 0 && host.DiskUsed+host.DiskFree > 0 {
		s.Machine.DiskUsed, s.Machine.DiskSize = uint64(host.DiskUsed), uint64(host.DiskUsed+host.DiskFree)
	}
	reg := e.registry()
	names, _ := listed(reg)
	if len(names) == 0 {
		return s
	}
	vms := e.vms()
	var metrics map[string]msb.Metrics
	if vms.err == nil { // else msb is not there, or not answering: no second call
		metrics, _ = msb.Runner{Log: os.DevNull}.Metrics(ctx)
	}
	for _, name := range names {
		d, err := describe(reg, name, func() vmList { return vms })
		if err != nil {
			r := row(reg, vmList{}, name)
			s.Agents = append(s.Agents, watch.Agent{Name: name, State: r.State, Reason: r.Error})
			continue
		}
		a := watch.Agent{Name: name, Display: d.DisplayName, State: d.State, AtBoot: d.StartsAtBoot, Kit: d.Type + " " + d.Version,
			Hermes: d.Hermes, Created: day(d.CreatedAt), CPUs: d.CPUs, MemoryGiB: d.MemoryGiB, RootGiB: d.RootGiB, DockerGiB: d.DockerGiB,
			Services: d.Services, NoKeys: d.NoKeys}
		// msb measures any running VM, so its figures are shown whatever the unit says.
		if m, ok := metrics[name]; ok && vms.listed[name].Status == "running" {
			a.Live = &watch.Live{CPU: m.CPU, CPUs: m.CPUs, MemoryUsed: m.MemoryUsed, MemoryLimit: m.MemoryLimit,
				DiskUsed: m.DiskUsed, DiskSize: m.DiskSize, Uptime: m.Uptime}
		}
		s.Agents = append(s.Agents, a)
	}
	return s
}

// statPath is where the kernel counts the CPUs' time; tests replace it.
var statPath = "/proc/stat"

// cpuTimes is how many CPUs the kernel counts and the time they all spent busy and in all,
// since boot, in its ticks: the first line of /proc/stat, "cpu user nice system idle iowait irq
// softirq steal ..." (the guest times after them are already in user and nice), then one line
// per CPU. The CPUs are counted there, not asked of the Go runtime, which counts only those
// this process may run on while the times are every CPU's. Zeros when it cannot be read.
func cpuTimes(path string) (cores int, busy, total uint64) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, 0
	}
	lines := strings.Split(string(data), "\n")
	fields := strings.Fields(lines[0])
	if len(fields) < 9 || fields[0] != "cpu" {
		return 0, 0, 0
	}
	var times [8]uint64
	for i := range times {
		if times[i], err = strconv.ParseUint(fields[i+1], 10, 64); err != nil || times[i] > 1<<56 {
			return 0, 0, 0
		}
		total += times[i]
	}
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "cpu") {
			cores++
		}
	}
	return cores, total - times[3] - times[4], total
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
