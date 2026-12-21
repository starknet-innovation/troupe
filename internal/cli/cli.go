// Package cli is troupe's command line: global options, dispatch and help.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/starknet-innovation/troupe/internal/config"
	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/registry"
)

// usage is troupe's own help: the visible commands, one line each.
func usage() string {
	var commands []help.Row
	for _, c := range commandList {
		if !c.hidden {
			commands = append(commands, help.Row{Name: c.name, Desc: strings.ToUpper(c.summary[:1]) + c.summary[1:] + "."})
		}
	}
	return help.Render(help.Command{
		Summary:  "Manage Hermes agents, each in its own microVM (microsandbox).",
		Usage:    []string{"COMMAND [arguments]"},
		Commands: commands,
		Notes:    []string{"Run \"troupe COMMAND --help\" for a command's help."},
	})
}

// env is what every command gets: streams and a cancelable context.
type env struct {
	ctx      context.Context
	out, err io.Writer
}

// registry is every agent troupe created, each from a published kit.
func (e env) registry() registry.Registry {
	reg := registry.Registry{Data: config.DataDir()}
	if machine, err := config.LoadMachine(); err == nil {
		reg.Boundary = [2]string{machine.BoundaryPublic, machine.BoundaryPrivate}
	}
	return reg
}

type command func(e env, args []string) int

// entry is one top-level command. Hidden commands run like any other but are left out of
// help: units and other troupe commands call them, users do not.
type entry struct {
	name, summary string
	run           command
	hidden        bool
}

// commandList is every command of this build, sorted: the release's, plus the dev build's
// maintainer commands (devEntries).
var commandList = sorted(append([]entry{
	{"chat", "talk to a running agent from this terminal", chatCommand, false},
	{"config", "show and change this machine's settings", configCommand, false},
	{"create", "create a new agent from a published kit and start it", createCommand, false},
	{"doctor", "check whether this machine can host agents", doctorCommand, false},
	{"delete", "remove an agent entirely: its VM, keys and records; the name is free again", deleteCommand, false},
	{"drain", "let an agent finish its current work before a stop (called by stop)", drainCommand, true},
	{"vm", "start or stop an agent's VM (its unit's ExecStart and ExecStop)", vmCommand, true},
	{"list", "list this machine's agents: whether each runs, its kit and its sizes", listCommand, false},
	{"rebuild", "move an agent into a new VM on the same kit version, keeping Hermes's state and the workspace", rebuildCommand, false},
	{"reset", "factory reset: start an agent fresh from its kit, keeping it and its keys", resetCommand, false},
	{"resize", "change an agent's CPUs, memory or root disk in place", resizeCommand, false},
	{"restart", "restart an agent gracefully and wait until it is back", restartCommand, false},
	{"secret", "store an agent's API keys and declare them to its VM", secretCommand, false},
	{"show", "show one agent: whether it runs, its kit, its sizes and its services", showCommand, false},
	{"start", "start an agent and keep it starting at boot", startCommand, false},
	{"stop", "let an agent finish its work, then stop it and keep it stopped", stopCommand, false},
	{"units", "render the systemd unit templates (the installer installs them)", units, true},
	{"update", "update troupe to its latest release", updateCommand, false},
	{"upgrade", "move an agent onto the newest version of its kit, keeping Hermes's state and the workspace", upgradeCommand, false},
	{"version", "print troupe's version", version, false},
	{"watch", "watch this machine's agents live, on a full screen", watchCommand, false},
	{"whatsapp", "link an agent to WhatsApp", whatsappCommand, false},
}, devEntries...))

func sorted(entries []entry) []entry {
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	return entries
}

// commands finds a command by name, hidden or not.
var commands = func() map[string]command {
	m := map[string]command{}
	for _, c := range commandList {
		m[c.name] = c.run
	}
	return m
}()

// Main runs troupe with args (without the program name) and returns the exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	global := flag.NewFlagSet("troupe", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage())
			return 0
		}
		fmt.Fprintf(stderr, "troupe: %v\n\n%s", err, usage())
		return 2
	}
	rest := global.Args()
	if len(rest) == 0 {
		fmt.Fprint(stderr, usage())
		return 2
	}
	if rest[0] == "help" {
		fmt.Fprint(stdout, usage())
		return 0
	}
	run, ok := commands[rest[0]]
	if !ok {
		fmt.Fprintf(stderr, "troupe: unknown command %q\n\n%s", rest[0], usage())
		return 2
	}
	return run(env{ctx: ctx, out: stdout, err: stderr}, rest[1:])
}

// subcommand parses a command's flags; it returns ok=false with the exit code to use when
// parsing ends the command (help shown, or a usage error).
func subcommand(e env, name, help string, args []string, define func(*flag.FlagSet)) (rest []string, code int, ok bool) {
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	if define != nil {
		define(set)
	}
	if err := documented(name, help, set); err != nil {
		fmt.Fprintf(e.err, "troupe: %v\n", err)
		return nil, 1, false
	}
	// Flags may follow positional arguments ("show AGENT --json"): Parse stops at the first
	// positional, so take it and parse the rest again.
	for {
		if err := set.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(e.out, help)
				return nil, 0, false
			}
			fmt.Fprintf(e.err, "troupe %s: %v\n\n%s", name, err, usageOf(help))
			return nil, 2, false
		}
		args = set.Args()
		if len(args) == 0 {
			if os.Getenv("TROUPE_MSB_HOME") != "" && changesAgent(name) {
				fmt.Fprintf(e.err, "troupe %s: unset TROUPE_MSB_HOME; an agent's unit runs its VM from ~/.troupe/msb\n", name)
				return nil, 2, false
			}
			return rest, 0, true
		}
		rest, args = append(rest, args[0]), args[1:]
	}
}

// changesAgent names the commands that act on an agent. Its unit starts its VM from troupe's own
// microsandbox home, so with another one set they would act on a VM that is not the agent's, or
// find none (and a delete would then report one gone that still runs). vm is the unit's own.
func changesAgent(command string) bool {
	switch command, _, _ := strings.Cut(command, " "); command {
	case "create", "start", "stop", "restart", "drain", "reset", "resize", "upgrade", "rebuild", "delete", "secret", "reseed", "chat", "whatsapp":
		return true
	}
	return false
}

// documented refuses a flag the command's help does not describe on a line of its own, so help
// never drifts from the flags.
func documented(name, help string, set *flag.FlagSet) error {
	var missing []string
	set.VisitAll(func(f *flag.Flag) {
		if !regexp.MustCompile(`(?m)^  --` + regexp.QuoteMeta(f.Name) + `( |$)`).MatchString(help) {
			missing = append(missing, "--"+f.Name)
		}
	})
	if len(missing) > 0 {
		return fmt.Errorf("internal error: %s's help does not describe %s", name, strings.Join(missing, ", "))
	}
	return nil
}

// helpRequested reports whether a command was called as "COMMAND --help" or "COMMAND -h".
func helpRequested(args []string) bool {
	return len(args) > 0 && (args[0] == "--help" || args[0] == "-help" || args[0] == "-h")
}

// usageError prints the error and how the command is called to stderr, and returns the usage
// exit code.
func usageError(e env, help, format string, a ...any) int {
	fmt.Fprintf(e.err, "troupe: "+format+"\n\n%s", append(a, usageOf(help))...)
	return 2
}

// usageOf is a help's usage forms and where the rest is: a mistyped command needs the forms, and
// the whole help under the error pushes the error off the screen.
func usageOf(help string) string {
	_, forms, found := strings.Cut(help, "\nUsage:\n")
	if !found {
		return help
	}
	forms, _, _ = strings.Cut(forms, "\n\n")
	return "Usage:\n" + strings.TrimRight(forms, "\n") + "\n\nAdd --help for the whole help.\n"
}

// fail prints an error and returns exit code 1. An agent troupe does not know is exit code 2,
// and the error names the agents there are, the damaged ones too: the usual cause is a mistyped name.
func fail(e env, err error) int {
	var unknown registry.UnknownAgentError
	if errors.As(err, &unknown) {
		known := "There are no agents yet."
		if names, _ := listed(e.registry()); len(names) > 0 {
			known = "Agents: " + strings.Join(names, ", ") + "."
		}
		fmt.Fprintf(e.err, "troupe: no agent named %s. %s\n", unknown.Agent, known)
		return 2
	}
	fmt.Fprintf(e.err, "troupe: %v\n", err)
	return 1
}

// vmName is the shape of an agent's ID, which names its VM, its unit, its folders and its keys.
var vmName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// label is how progress lines name an agent: capitalized.
func label(name string) string {
	if name == "" {
		return name
	}
	return strings.ToUpper(name[:1]) + name[1:]
}
