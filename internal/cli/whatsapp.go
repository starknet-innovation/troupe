package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/starknet-innovation/troupe/internal/agent"
	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/progress"
)

var whatsappHelp = help.Render(help.Command{
	Summary:  "Link an agent to WhatsApp, for a kit that uses it.",
	Usage:    []string{"whatsapp link AGENT"},
	Commands: []help.Row{{Name: "link AGENT", Desc: "Link the agent's number with a QR code and say who its admin is; again, to link it anew or change the admin."}},
	Args:     []help.Arg{{Name: "AGENT", Desc: "The agent."}},
	Notes: []string{
		"create ends with this step. It is for later: a lost link, a step stopped halfway, a reset, a new admin.",
		"The agent answers nobody while it runs. The agent keeps everything else it has.",
	},
})

func whatsappCommand(e env, args []string) int {
	if helpRequested(args) {
		fmt.Fprint(e.out, whatsappHelp)
		return 0
	}
	if len(args) == 0 || args[0] != "link" {
		return usageError(e, whatsappHelp, "whatsapp needs link")
	}
	rest, code, ok := subcommand(e, "whatsapp link", whatsappHelp, args[1:], nil)
	if !ok {
		return code
	}
	if len(rest) != 1 {
		return usageError(e, whatsappHelp, "whatsapp link: name one agent")
	}
	a, err := lifecycleAgent(e, "whatsapp", rest[0], true)
	if err != nil {
		return fail(e, err)
	}
	if !hasWhatsApp(e, rest[0]) {
		return fail(e, fmt.Errorf("%s has no WhatsApp: its kit does not use it", a.Printer.Agent))
	}
	// The link stops the gateway for a while, which a move or a reset under way must not meet.
	if a.Busy() {
		return fail(e, errors.New("another troupe command is at work on this machine; nothing changed, try again once it is done"))
	}
	if !terminal(os.Stdin) || !terminal(os.Stdout) {
		return fail(e, errors.New("whatsapp link needs a terminal"))
	}
	return linkWhatsApp(e, a)
}

// hasWhatsApp: the agent's kit carries the tool that links it.
func hasWhatsApp(e env, name string) bool {
	kit, err := e.registry().Base(name)
	return err == nil && exists(filepath.Join(kit, "tools", agent.WhatsAppTool))
}

// linkWhatsApp runs the kit's steps on this terminal; without one it only says how.
func linkWhatsApp(e env, a *agent.Agent) int {
	if !terminal(os.Stdin) || !terminal(os.Stdout) {
		notLinked(a)
		return 0
	}
	a.Printer.Print("whatsapp", progress.Started, "Linking WhatsApp; Ctrl+C leaves it for later")
	if err := a.LinkWhatsApp(e.ctx, operatorTerminal()); errors.Is(err, agent.ErrNotLinked) {
		// The kit's tool said why on the terminal.
		notLinked(a)
		return 1
	} else if err != nil {
		return a.Report(err)
	}
	a.Printer.Print("whatsapp", progress.OK, "Linked")
	return 0
}

// notLinked says how to finish the link; the agent may still be on an earlier one.
func notLinked(a *agent.Agent) {
	a.Printer.Print("whatsapp", progress.Info, "To finish linking WhatsApp, when you are ready: troupe whatsapp link "+a.Name)
}

func operatorTerminal() agent.Terminal {
	return agent.Terminal{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}
}
