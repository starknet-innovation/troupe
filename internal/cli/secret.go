package cli

import (
	"errors"
	"fmt"
	"sort"

	"github.com/starknet-innovation/troupe/internal/agent"
	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/published"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/secret"
)

var secretHelp = help.Render(help.Command{
	Summary: "Store an agent's API keys, as strongly as this machine allows, and declare them to its VM.",
	Usage:   []string{"secret set AGENT SERVICE", "secret check AGENT"},
	Commands: []help.Row{
		{Name: "set AGENT SERVICE", Desc: "Ask for a key (hidden) and store it at the agent's key protection. Adds or rotates."},
		{Name: "check AGENT", Desc: "Check every key the agent needs is stored and readable, and declared to its VM for its hosts."},
	},
	Args: []help.Arg{
		{Name: "AGENT", Desc: "The agent."},
		{Name: "SERVICE", Desc: "A service the agent's kit declares, such as github."},
	},
	Notes: []string{
		"set asks for sudo. No command ever shows a key, and no key ever enters the VM.",
		"A VM reads its keys when it starts: set lets a running agent finish its work, then restarts its VM.",
		"Revoke a rotated key's old value once set has finished.",
	},
})

func secretCommand(e env, args []string) int {
	if helpRequested(args) {
		fmt.Fprint(e.out, secretHelp)
		return 0
	}
	if len(args) == 0 {
		return usageError(e, secretHelp, "secret needs set or check")
	}
	action := args[0]
	rest, code, ok := subcommand(e, "secret "+action, secretHelp, args[1:], nil)
	if !ok {
		return code
	}
	if !(action == "set" && len(rest) == 2 || action == "check" && len(rest) == 1) {
		return usageError(e, secretHelp, "secret %s: wrong arguments", action)
	}
	name := rest[0]
	a, err := lifecycleAgent(e, "secret", name, true)
	if err != nil {
		return fail(e, err)
	}
	store, err := agentStore(e, name)
	if err != nil {
		return fail(e, err)
	}
	if action == "check" {
		return secretCheck(e, a, store)
	}

	service := rest[1]
	reg := e.registry()
	// A key for a service the agent's kit declares but the agent was created without: the
	// service joins the agent's record once its key is stored.
	svc, added, err := agentService(reg, name, service, store)
	if err != nil {
		return fail(e, err)
	}
	// A run that stopped partway may have stopped on this very key: rotating one is how it gets
	// finished. A new service would change what that run was started with.
	if added && agent.Open(name) {
		return fail(e, fmt.Errorf("an earlier run on %s stopped partway; finish it first (run it again)", name))
	}
	// A run under way has read the keys it goes on with: this one would be stored and not used.
	if a.Busy() {
		return fail(e, fmt.Errorf("another troupe command is at work on this machine; nothing changed, try again once it is done"))
	}
	// sudo before the key is asked: storing it and restarting the VM's unit both need it.
	stopSudo, err := askSudo(e.ctx)
	if err != nil {
		return fail(e, err)
	}
	defer stopSudo()
	if err := store.Set(e.ctx, service); err != nil {
		var f secret.Failure
		switch {
		case errors.Is(err, secret.ErrInterrupted):
			a.Printer.Print("secret "+service, progress.Failed, "Interrupted; nothing changed")
			return 130
		case errors.As(err, &f):
			a.Printer.Print("secret "+service, progress.Failed, f.Class)
			return 1
		}
		return a.Report(err)
	}
	if added {
		folder, err := reg.Folder(name)
		if err != nil {
			return fail(e, err)
		}
		if _, err := published.Change(folder, func(rec *registry.Record) { rec.Services = append(rec.Services, service) }); err != nil {
			return fail(e, err)
		}
	}
	a.Printer.Print("secret "+service, progress.OK, "Stored")
	return a.Report(a.Rekey(e.ctx, svc))
}

// agentService is one of the agent's services by name. A service its kit declares but the
// agent has no key for yet is added to store (added), to be recorded once its key is stored.
func agentService(reg registry.Registry, name, service string, store *secret.Store) (svc secret.Service, added bool, err error) {
	for _, s := range store.Services {
		if s.Name == service {
			return s, false, nil
		}
	}
	base, err := reg.Base(name)
	if err != nil {
		return svc, false, err
	}
	declared, err := secret.KitServices(base)
	if err != nil {
		return svc, false, err
	}
	for _, s := range declared {
		if s.Name == service {
			store.Services = append(store.Services, s.Service())
			return s.Service(), true, nil
		}
	}
	return svc, false, fmt.Errorf("%s's kit declares no service named %s", name, service)
}

// secretCheck compares the key store, the agent's services and what msb holds for its VM.
func secretCheck(e env, a *agent.Agent, store *secret.Store) int {
	records, err := a.Runner.Inventory(e.ctx)
	if err != nil {
		return a.Report(agent.Failure{Step: "secret check", Class: "inventory_unreadable"})
	}
	record, exists := records[a.Name]
	declared := agent.SecretProblems(record, store.Services)
	failed := 0
	for _, r := range store.Check() {
		problem := r.Problem
		if problem == "" && exists {
			problem = declared[r.Service]
		}
		delete(declared, r.Service)
		switch {
		case problem != "":
			a.Printer.Print("secret "+r.Service, progress.Failed, problem)
			failed++
		case exists:
			a.Printer.Print("secret "+r.Service, progress.OK, "Stored, readable, declared to the VM for its hosts")
		default:
			a.Printer.Print("secret "+r.Service, progress.OK, "Stored, readable; the VM does not exist yet")
		}
	}
	// What the VM declares that no service of the agent names.
	var extra []string
	for name, problem := range declared {
		if exists && problem != "" {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	for _, name := range extra {
		a.Printer.Print("secret "+name, progress.Failed, declared[name])
		failed++
	}
	if failed > 0 {
		return 1
	}
	return 0
}
