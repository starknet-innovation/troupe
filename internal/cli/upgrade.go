package cli

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/starknet-innovation/troupe/internal/agent"
	"github.com/starknet-innovation/troupe/internal/budget"
	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/published"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/secret"
)

var upgradeHelp = help.Render(help.Command{
	Summary: "Move an agent onto the newest version of its kit, keeping Hermes's state and the workspace.",
	Usage:   []string{"upgrade AGENT [flags]"},
	Args:    []help.Arg{{Name: "AGENT", Desc: "The agent to upgrade."}},
	Flags:   []help.Flag{{Name: "force", Desc: "Upgrade even over the machine's resource budget.", Default: "ask"}},
	Notes: []string{
		"Takes only a newer version of the same MAJOR; a new MAJOR means creating the agent again.",
		"Replaces the agent's edits to seeded skills and scripts; copies go to ~/.local/state/live-apply/.",
		"Asks for sudo, then for any key the new version needs.",
		keptNote,
		"If it stops partway, run it again: it resumes.",
	},
})

// keptNote is what a move into a new VM keeps.
const keptNote = "Keeps Hermes's state (memory, sessions, skills, settings) and /home/agent/workspace only: the Docker disk and the rest of the root disk start empty."

var rebuildHelp = help.Render(help.Command{
	Summary: "Move an agent into a new VM on the same kit version, keeping Hermes's state and the workspace.",
	Usage:   []string{"rebuild AGENT [flags]"},
	Args:    []help.Arg{{Name: "AGENT", Desc: "The agent to rebuild."}},
	Flags:   []help.Flag{{Name: "force", Desc: "Rebuild even over the machine's resource budget.", Default: "ask"}},
	Notes: []string{
		"For a VM that is damaged but still boots: the same move as an upgrade, with no new version.",
		keptNote,
		"Lets the current work finish first, and ends with one model turn. Asks for sudo.",
		"If it stops partway, run it again: it resumes. It also resumes a stopped upgrade.",
	},
})

// rebuildCommand moves the agent into a fresh VM of the kit version it is pinned to.
func rebuildCommand(e env, args []string) int {
	force := false
	rest, code, ok := subcommand(e, "rebuild", rebuildHelp, args, func(set *flag.FlagSet) {
		set.BoolVar(&force, "force", false, "")
	})
	if !ok {
		return code
	}
	if len(rest) != 1 {
		return usageError(e, rebuildHelp, "rebuild: name one agent")
	}
	if err := known(e, rest[0]); err != nil {
		return fail(e, err)
	}
	return move(e, "rebuild", rest[0], askBudget(force))
}

// move is agent.Migrate onto the version the agent's record pins, or the rest of a move that
// stopped partway, then the last step of the upgrade it belongs to, if any.
func move(e env, command, name string, mode budgetMode) int {
	if code := runTransaction(e, command, name, mode, func(a *agent.Agent, o agent.RecreateOptions) error {
		return a.Migrate(e.ctx, o)
	}); code != 0 {
		return code
	}
	rec, err := e.registry().Record(name)
	if err != nil {
		return fail(e, err)
	}
	if mark := upgradeMark(name); mark != markSeeds && mark != markMove(rec.Reference) {
		return 0 // no upgrade, or one that stopped before it pinned its version
	}
	if err := markUpgrade(name, markSeeds); err != nil {
		return fail(e, err)
	}
	return finishUpgrade(e, command, name)
}

// An upgrade under way leaves a mark: "move REFERENCE" from before that version is pinned until
// the agent is in its new VM, then "seeds" until its seeded skills are the new version's. A run
// stopped at any point is finished by the next.
const markSeeds = "seeds"

func markMove(reference string) string { return "move " + reference }

func markPath(name string) string { return agent.LogFile(name, "upgrade-pending") }

func upgradeMark(name string) string {
	data, _ := os.ReadFile(markPath(name))
	return string(data)
}

func markUpgrade(name, mark string) error {
	if err := os.MkdirAll(filepath.Dir(markPath(name)), 0o700); err != nil {
		return err
	}
	return os.WriteFile(markPath(name), []byte(mark), 0o600)
}

func upgradeCommand(e env, args []string) int {
	force := false
	rest, code, ok := subcommand(e, "upgrade", upgradeHelp, args, func(set *flag.FlagSet) {
		set.BoolVar(&force, "force", false, "")
	})
	if !ok {
		return code
	}
	if len(rest) != 1 {
		return usageError(e, upgradeHelp, "upgrade: name one agent")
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
	current, err := reg.Record(name)
	if err != nil {
		return fail(e, err)
	}
	a, err := lifecycleAgent(e, "upgrade", name, true)
	if err != nil {
		return fail(e, err)
	}
	mark := upgradeMark(name)
	// A move that stopped partway, or that was pinned and never began, resumes on the version it
	// pinned, before anything else.
	if agent.Open(name) || mark == markMove(current.Reference) {
		a.Printer.Print("upgrade", progress.Info, "Resuming the move that stopped partway")
		return move(e, "upgrade", name, askBudget(force))
	}
	// The budget first (the agent keeps its sizes), then sudo: a declined confirmation asks
	// for nothing.
	kit, err := agent.ReadKit(reg, name)
	if err != nil {
		return fail(e, err)
	}
	if err := checkBudget(e, a.Runner, a.Printer, budget.Want{Name: name, CPUs: kit.CPUs, MemoryGiB: kit.MemoryGiB}, askBudget(force)); err != nil {
		return a.Report(budgetFailure(err))
	}
	stopSudo, err := askSudo(e.ctx)
	if err != nil {
		return fail(e, err)
	}
	defer stopSudo()

	logPath := agent.LogFile(name, "upgrade.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return fail(e, err)
	}
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fail(e, err)
	}
	defer logFile.Close()
	docker := published.Docker{Log: msb.LogWriter(logFile)}
	repository := current.Reference[:strings.LastIndex(current.Reference, ":")]
	host, _, _ := strings.Cut(repository, "/")
	a.Printer.Print("kit", progress.Started, "Finding the latest "+repository+" kit")
	img, err := resolve(e, docker, repository, host)
	if err != nil {
		return a.Report(agent.Failure{Step: "kit", Class: err.Error()})
	}
	on := current.Reference[strings.LastIndex(current.Reference, ":")+1:]
	same, err := upgradeStep(img.Type, img.Version, on, name)
	switch {
	case err != nil:
		return a.Report(agent.Failure{Step: "kit", Class: err.Error()})
	case same:
		a.Printer.Print("upgrade", progress.Info, fmt.Sprintf("%s is already on %s %s, the latest", a.Printer.Agent, img.Type, on))
		if mark == markSeeds {
			return finishUpgrade(e, "upgrade", name)
		}
		return 0
	}
	newKit, err := docker.Extract(e.ctx, reg.Data, img)
	if err != nil {
		return a.Report(agent.Failure{Step: "kit", Class: err.Error()})
	}
	oldKit := registry.KitFolder(reg.Data, current.Reference)
	a.Printer.Print("kit", progress.OK, fmt.Sprintf("%s %s, from %s", img.Type, img.Version, on))
	// The old version's files stay: another agent may still be on it, or move back to it.
	if err := sameSlackApp(oldKit, newKit); err != nil {
		return a.Report(agent.Failure{Step: "kit", Class: err.Error()})
	}
	added, err := upgradeKeys(e, a, newKit, name, current)
	if err != nil {
		if errors.Is(err, secret.ErrInterrupted) {
			return a.Report(agent.ErrInterrupted)
		}
		return a.Report(agent.Failure{Step: "keys", Class: err.Error()})
	}

	// The version and the services only it declares are pinned in one write, and undone in one:
	// the record never names a service its kit lacks.
	if err := markUpgrade(name, markMove(img.Reference)); err != nil {
		return fail(e, err)
	}
	restore, err := published.Change(folder, func(rec *registry.Record) {
		rec.Reference, rec.Version = img.Reference, img.Version
		rec.Services = append(rec.Services, added...)
	})
	if err != nil {
		return fail(e, err)
	}
	a.Printer.Print("upgrade", progress.Info, fmt.Sprintf("%s pinned to %s %s", a.Printer.Agent, img.Type, img.Version))
	if code := move(e, "upgrade", name, skipBudget); code != 0 {
		// A move that never began leaves the agent on its old version; one that began, or was
		// done, is finished on the new one when troupe upgrade runs again.
		if !agent.Open(name) && upgradeMark(name) == markMove(img.Reference) {
			restore()
			os.Remove(markPath(name))
		}
		return code
	}
	a.Printer.Print("upgrade", progress.OK, fmt.Sprintf("%s is on %s %s", a.Printer.Agent, img.Type, img.Version))
	return 0
}

// finishUpgrade is an upgrade's last step, after the move: the agent's seeded skills and
// scripts become the new version's. The mark goes only once they match.
func finishUpgrade(e env, command, name string) int {
	a, err := lifecycleAgent(e, command, name, true)
	if err != nil {
		return fail(e, err)
	}
	seeds, err := agentSeeds(e, name)
	if err != nil {
		return fail(e, err)
	}
	if code := a.Report(a.ApplySeeds(e.ctx, seeds)); code != 0 {
		return code
	}
	if err := os.Remove(markPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(e, err)
	}
	return 0
}

// agentSeeds are the seeds an agent's home is composed from: its kit's, then its own.
func agentSeeds(e env, name string) (agent.Seeds, error) {
	reg := e.registry()
	base, err := reg.Base(name)
	if err != nil {
		return agent.Seeds{}, err
	}
	folder, err := reg.Folder(name)
	if err != nil {
		return agent.Seeds{}, err
	}
	return agent.Seeds{Kits: []string{base, folder}}, nil
}

// upgradeStep is the version rule: the latest equal to the agent's is nothing to move (same);
// newer within the same MAJOR is an upgrade; older, or another MAJOR, is refused.
func upgradeStep(typ, latest, on, name string) (same bool, err error) {
	order, err := published.Compare(latest, on)
	switch {
	case err != nil:
		return false, err
	case order == 0:
		return true, nil
	case order < 0:
		return false, fmt.Errorf("the latest %s is %s, older than the agent's %s", typ, latest, on)
	case published.Major(latest) != published.Major(on):
		return false, fmt.Errorf("%s %s is a new MAJOR version; recreate the agent instead (troupe delete %s, then troupe create %s)", typ, latest, name, typ)
	}
	return false, nil
}

// sameSlackApp refuses an upgrade whose kit asks for a different Slack app: new scopes or events
// need the operator to change the app in Slack, which a move cannot do or prove.
func sameSlackApp(oldKit, newKit string) error {
	before, errBefore := os.ReadFile(filepath.Join(oldKit, "slack-app-manifest.json"))
	after, errAfter := os.ReadFile(filepath.Join(newKit, "slack-app-manifest.json"))
	if os.IsNotExist(errBefore) && os.IsNotExist(errAfter) {
		return nil
	}
	if os.IsNotExist(errBefore) != os.IsNotExist(errAfter) {
		return errors.New("the new version adds or drops the Slack app; recreate the agent")
	}
	if errBefore != nil || errAfter != nil {
		return errors.New("slack_manifest_unreadable")
	}
	if !bytes.Equal(before, after) {
		return fmt.Errorf("the new version's Slack app manifest differs (%s); recreate the agent with a new Slack app", filepath.Join(newKit, "slack-app-manifest.json"))
	}
	return nil
}

// upgradeKeys asks for and stores every key the new version requires that the agent lacks, and
// returns their services for the record: the new VM is created with them. Until the new version
// is pinned a stored key is only a file no service names. A missing Slack token is refused: a
// move cannot add a Slack app.
func upgradeKeys(e env, a *agent.Agent, newKit, name string, current registry.Record) (added []string, err error) {
	declared, err := secret.KitServices(newKit)
	if err != nil {
		return nil, err
	}
	for _, s := range declared {
		if !s.Required || contains(current.Services, s.Name) {
			continue
		}
		if s.Slack {
			return nil, fmt.Errorf("the new version requires a %s key %s cannot be given in place; recreate the agent", s.Name, a.Printer.Agent)
		}
		if s.Help != "" {
			a.Printer.Print("keys", progress.Info, s.Help)
		}
		value, err := readSecret(e.ctx)(s.Prompt + " (hidden): ")
		if err != nil {
			return nil, err
		}
		if len(strings.TrimSpace(string(value))) == 0 {
			return nil, fmt.Errorf("%s is required by the new version", s.Name)
		}
		if err := storeKey(e, s, value, name); err != nil {
			return nil, err
		}
		added = append(added, s.Name)
		a.Printer.Print("keys", progress.OK, s.Name+" stored")
	}
	return added, nil
}
