package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"github.com/starknet-innovation/troupe/internal/agent"
	"github.com/starknet-innovation/troupe/internal/budget"
	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/published"
	"github.com/starknet-innovation/troupe/internal/registry"
)

var resetHelp = help.Render(help.Command{
	Summary: "Factory reset an agent: start it fresh from its kit, keeping the agent and its keys.",
	Usage:   []string{"reset AGENT [flags]"},
	Args:    []help.Arg{{Name: "AGENT", Desc: "The agent to reset."}},
	Flags: []help.Flag{
		{Name: "check", Desc: "Only check that a reset would pass (exit 0); no prompt, no sudo, only Docker's build cache changes.", Default: "off"},
		{Name: "yes", Desc: "Answer the confirmation, for scripts.", Default: "ask"},
		{Name: "force", Desc: "Reset even over the machine's resource budget.", Default: "ask"},
	},
	Notes: []string{
		"Erases what the agent learned: its memory, sessions, workspace and the skills it changed.",
		"Lets its current work finish first. Asks to confirm, then for sudo.",
		"If it stops partway, run it again: it resumes.",
	},
})

var deleteHelp = help.Render(help.Command{
	Summary: "Remove an agent entirely: its VM, keys, records and logs; the name is free again.",
	Usage:   []string{"delete AGENT"},
	Args:    []help.Arg{{Name: "AGENT", Desc: "The agent to delete."}},
	Notes: []string{
		"Cannot be undone. Asks you to type the agent's name as shown, then for sudo.",
		"Does not revoke its keys at their providers or delete its Slack app: it reminds you to.",
		"If it stops partway, run it again: it finishes.",
	},
})

var resizeHelp = help.Render(help.Command{
	Summary: "Change an agent's CPUs, memory or root disk in place, keeping everything it has.",
	Usage:   []string{"resize AGENT [flags]"},
	Args:    []help.Arg{{Name: "AGENT", Desc: "The agent to resize."}},
	Flags: []help.Flag{
		{Name: "cpu", Value: "N|max", Desc: "CPUs; max is all this machine has.", Default: "unchanged"},
		{Name: "memory", Value: "GiB|max", Desc: "Memory in GiB; max is all that is left after the host's reserve and the VM's overhead.", Default: "unchanged"},
		{Name: "storage", Value: "GiB|max", Desc: "Root disk in GiB; it can only grow. max adds all the free disk left (after 10% kept free).", Default: "unchanged"},
		{Name: "force", Desc: "Resize even over the machine's resource budget.", Default: "ask"},
	},
	Notes: []string{
		"The VM keeps both its disks and everything on them: only its sizes change.",
		"Lets a running agent finish its work, stops its VM, changes it and starts it again. Asks for sudo.",
		"The Docker disk keeps the size it was created with: microsandbox cannot resize it.",
	},
})

var chatHelp = help.Render(help.Command{
	Summary: "Talk to a running agent from this terminal, in Hermes's own chat.",
	Usage:   []string{"chat AGENT"},
	Args:    []help.Arg{{Name: "AGENT", Desc: "The agent to talk to."}},
	Notes:   []string{"The agent keeps running and serving its other channels."},
})

func resetCommand(e env, args []string) int {
	check, yes, force := false, false, false
	rest, code, ok := subcommand(e, "reset", resetHelp, args, func(set *flag.FlagSet) {
		set.BoolVar(&check, "check", false, "")
		set.BoolVar(&yes, "yes", false, "")
		set.BoolVar(&force, "force", false, "")
	})
	if !ok {
		return code
	}
	if len(rest) != 1 {
		return usageError(e, resetHelp, "reset: name one agent")
	}
	name := rest[0]
	if err := known(e, name); err != nil {
		return fail(e, err)
	}
	if check {
		return runTransaction(e, "reset", name, reportBudget, func(a *agent.Agent, o agent.RecreateOptions) error {
			return a.Check(e.ctx, o)
		})
	}
	if !yes {
		answer, err := readLine(e.ctx, fmt.Sprintf("Reset %s? This erases its memory, sessions, workspace and learned skills; "+
			"it keeps the agent and its keys. [y/N] ", name))
		if err != nil || (answer != "y" && answer != "yes") {
			fmt.Fprintf(e.err, "troupe: %s was not reset\n", name)
			return 1
		}
	}
	return runRecreate(e, name, false, askBudget(force))
}

func deleteCommand(e env, args []string) int {
	rest, code, ok := subcommand(e, "delete", deleteHelp, args, nil)
	if !ok {
		return code
	}
	if len(rest) != 1 {
		return usageError(e, deleteHelp, "delete: name one agent")
	}
	name := rest[0]
	if !vmName.MatchString(name) {
		return usageError(e, deleteHelp, "delete: malformed agent name: %s", name)
	}
	if strings.HasSuffix(name, "-lab") {
		return usageError(e, deleteHelp, "delete: %s is a Lab, never an agent", name)
	}
	reg := e.registry()
	// An agent troupe knows, or what troupe kept of one (a create that failed partway): its own
	// receipts or the folder it wrote. Never a keys folder alone (other tools keep theirs in the
	// same place) and never a VM troupe has no record of.
	folder := filepath.Join(reg.Data, "agents", name)
	if !agent.Existed(name) && !exists(folder) {
		return fail(e, fmt.Errorf("troupe has no agent named %s", name))
	}
	if reservedName(name) {
		return fail(e, fmt.Errorf("%s is a name troupe reserves", name))
	}
	// Confirmed with the name people read (as created, such as "Mr. Doyle"), not the ID. Shown
	// between plain quotes exactly as it must be typed: agentNames holds it to printable text.
	display := displayName(reg, name)
	typed, err := readLine(e.ctx, fmt.Sprintf("Deleting %s removes its VM, memory, keys and records for good. Type \"%s\" to delete it: ", display, display))
	if err != nil || typed != display {
		fmt.Fprintf(e.err, "troupe: %s was not deleted\n", display)
		return 1
	}
	a, err := lifecycleAgent(e, "delete", name, false)
	if err != nil {
		return fail(e, err)
	}
	return a.Report(a.Delete(e.ctx, folder))
}

func chatCommand(e env, args []string) int {
	rest, code, ok := subcommand(e, "chat", chatHelp, args, nil)
	if !ok {
		return code
	}
	if len(rest) != 1 {
		return usageError(e, chatHelp, "chat: name one agent")
	}
	a, err := lifecycleAgent(e, "chat", rest[0], true)
	if err != nil {
		return fail(e, err)
	}
	if !terminal(os.Stdin) || !terminal(os.Stdout) {
		return fail(e, errors.New("chat needs a terminal"))
	}
	kit, err := e.registry().Base(rest[0])
	if err != nil {
		return fail(e, err)
	}
	defaults, err := published.ReadDefaults(kit)
	if err != nil {
		return fail(e, err)
	}
	return a.Report(a.Chat(e.ctx, defaults.ChatProfile, operatorTerminal()))
}

// reservedName is a name whose records would collide with troupe's own shared ones
// (sandbox-pairs/collector.json is the collector's pause record).
func reservedName(name string) bool { return name == "collector" }

// known fails unless troupe knows the agent.
func known(e env, name string) error {
	if !vmName.MatchString(name) {
		return fmt.Errorf("malformed agent name: %s", name)
	}
	_, err := e.registry().Folder(name)
	return err
}

// terminal reports whether f is a terminal. It goes through SyscallConn, never Fd, as
// secret's termios does: Fd would switch f to blocking mode.
func terminal(f *os.File) bool {
	conn, err := f.SyscallConn()
	if err != nil {
		return false
	}
	var t syscall.Termios
	var errno syscall.Errno
	if err := conn.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	}); err != nil {
		return false
	}
	return errno == 0
}

func resizeCommand(e env, args []string) int {
	var f sizeFlags
	force := false
	rest, code, ok := subcommand(e, "resize", resizeHelp, args, func(set *flag.FlagSet) {
		f.register(set, false)
		set.BoolVar(&force, "force", false, "")
	})
	if !ok {
		return code
	}
	if len(rest) != 1 || !f.given() {
		return usageError(e, resizeHelp, "resize: name one agent and at least one new size")
	}
	if err := f.inRange(); err != nil {
		return usageError(e, resizeHelp, "resize: %v", err)
	}
	name := rest[0]
	if err := known(e, name); err != nil {
		return fail(e, err)
	}
	reg := e.registry()
	folder, err := reg.Folder(name)
	if err != nil {
		return fail(e, err)
	}
	rec, err := reg.Record(name)
	if err != nil {
		return fail(e, err)
	}
	if f.storage.n > 0 && f.storage.n < rec.RootGiB {
		return fail(e, fmt.Errorf("the root disk can only grow: %s has %d GiB", name, rec.RootGiB))
	}
	if agent.Open(name) {
		return fail(e, fmt.Errorf("an earlier run on %s stopped partway; finish it first (run it again)", name))
	}
	current := published.Defaults{CPUs: rec.CPUs, MemoryGiB: rec.MemoryGiB, RootGiB: rec.RootGiB, DockerGiB: rec.DockerGiB}
	a, err := lifecycleAgent(e, "resize", name, true)
	if err != nil {
		return fail(e, err)
	}
	room, err := machineRoom(e, a.Runner, f, name)
	if err != nil {
		return a.Report(budgetFailure(err))
	}
	sizes, err := f.resolve(current, room, true)
	if err != nil {
		return a.Report(budgetFailure(err))
	}
	if sizes == current {
		a.Printer.Print("resize", progress.Info, a.Printer.Agent+" already has these sizes: "+f.describe(sizes))
		return 0
	}
	next := budget.Want{Name: name, CPUs: sizes.CPUs, MemoryGiB: sizes.MemoryGiB, DiskGrowthGiB: sizes.RootGiB - rec.RootGiB}
	if err := checkBudget(e, a.Runner, a.Printer, next, askBudget(force)); err != nil {
		return a.Report(budgetFailure(err))
	}
	a.Printer.Print("resize", progress.Info, "New sizes: "+f.describe(sizes))
	from := agent.Sizes{CPUs: rec.CPUs, MemoryGiB: rec.MemoryGiB, RootGiB: rec.RootGiB, DockerGiB: rec.DockerGiB}
	to := agent.Sizes{CPUs: sizes.CPUs, MemoryGiB: sizes.MemoryGiB, RootGiB: sizes.RootGiB, DockerGiB: rec.DockerGiB}
	// The record follows the VM: written once msb holds the new sizes, so the two never differ
	// for longer than this call, whichever way it ends.
	return a.Report(a.Resize(e.ctx, from, to, func() error {
		_, err := published.Change(folder, func(r *registry.Record) {
			r.CPUs, r.MemoryGiB, r.RootGiB = to.CPUs, to.MemoryGiB, to.RootGiB
		})
		return err
	}))
}

// sizesInRange refuses a negative or absurd size before it reaches any sum.
func sizesInRange(cpus, memoryGiB, storageGiB int) error {
	switch {
	case cpus < 0 || memoryGiB < 0 || storageGiB < 0:
		return errors.New("sizes must be positive whole numbers")
	case cpus > published.MaxCPUs || memoryGiB > published.MaxMemoryGiB || storageGiB > published.MaxDiskGiB:
		return fmt.Errorf("sizes must be at most %d CPUs, %d GiB of memory and %d GiB of disk", published.MaxCPUs, published.MaxMemoryGiB, published.MaxDiskGiB)
	}
	return nil
}
