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
// msb measures of their VMs, and the machine's free memory and disk. It asks msb for its list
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
	s.MemoryFree = memoryAvailable(paths.Meminfo)
	if host := budgetMeasure(paths); host.DiskFree > 0 {
		s.DiskFree = uint64(host.DiskFree)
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

// memoryAvailable is the machine's MemAvailable in bytes, 0 when it cannot be read.
func memoryAvailable(meminfo string) uint64 {
	file, err := os.Open(meminfo)
	if err != nil {
		return 0
	}
	defer file.Close()
	for scanner := bufio.NewScanner(file); scanner.Scan(); {
		if fields := strings.Fields(scanner.Text()); len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kb, _ := strconv.ParseUint(fields[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}
