package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/starknet-innovation/troupe/internal/guest"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
)

// Start enables and starts the agent's host unit, which boots the VM, and waits until the
// gateway, a service of the VM's own systemd, runs (and, for Slack kits, Slack is connected).
// Boot starts it again.
func (a *Agent) Start(ctx context.Context) error {
	s, err := a.begin(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	records, err := a.Runner.Inventory(ctx)
	if err != nil {
		return Failure{"preflight", "inventory_unreadable"}
	}
	// A unit for a VM that does not exist would restart forever.
	if _, exists := records[a.Name]; !exists {
		return Failure{"preflight", "vm_missing; create the agent first"}
	}
	if a.moving() {
		return Failure{"preflight", "move_open; the agent's state is in its backup: finish the upgrade or rebuild first (run it again)"}
	}
	// A VM left running outside the unit is handed to it, as a creation does.
	if err := a.adopt(ctx, "start"); err != nil {
		return err
	}
	if err := a.systemctl("enable", a.Unit()); err != nil {
		return Failure{"start", "vm_unit_enable_failed"}
	}
	// The VM's own systemd starts the enabled gateway; enabling it again covers a VM whose
	// first start never finished.
	if err := a.gatewayStart(ctx); err != nil {
		return a.orInterrupted(ctx, Failure{"start", "gateway_start_failed"})
	}
	waiting := "Waiting for the gateway"
	if a.Slack {
		waiting = "Waiting for the gateway and Slack"
	}
	a.Printer.Print("start", progress.Started, waiting)
	if err := a.waitReady(ctx); err != nil {
		return err
	}
	a.Printer.Print("start", progress.OK, "Running; boot will start it")
	return nil
}

// waitReady polls until the gateway's service is active in the VM and the guest reports the
// gateway ready.
func (a *Agent) waitReady(ctx context.Context) error {
	args := []string{}
	if a.Slack {
		args = []string{"--platform", "slack"}
	}
	for try := 0; try < a.Timing.ReadyTries; try++ {
		if g, err := a.gateway(ctx); err == nil && g.Active {
			result, err := a.call(ctx, 120*time.Second, "ready", args...)
			if errors.Is(err, ErrInterrupted) {
				return err
			}
			if err == nil && result != nil && result["status"] == "passed" {
				return nil
			}
		}
		if err := sleep(ctx, a.Timing.ReadyEvery); err != nil {
			return err
		}
	}
	return Failure{"start", "gateway_not_ready"}
}

// Stop lets the current work finish, then stops and disables the host unit, whose stop stops
// the gateway through the VM's systemd and shuts the VM down, and waits until the VM is gone,
// freeing its memory at once.
// A failed drain leaves the agent running untouched.
func (a *Agent) Stop(ctx context.Context, capMinutes int) (err error) {
	s, err := a.begin(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	if !UnitUp(a.Name) && a.vmStopped(ctx) {
		if err := a.systemctl("disable", a.Unit()); err != nil {
			return Failure{"stop", "vm_unit_disable_failed"}
		}
		a.Printer.Print("stop", progress.OK, "Already stopped; boot will not start it")
		return nil
	}
	a.Printer.Print("stop", progress.Started, "Letting the current work finish, then stopping")
	// Drained but never stopped: the agent must not stay refusing work.
	draining := true
	defer func() {
		if err != nil && draining {
			a.quietCancel()
		}
	}()
	if err := a.Drain(ctx, capMinutes); err != nil {
		draining = false // the drain cleared its own marker
		if errors.Is(err, ErrInterrupted) {
			return err
		}
		return Failure{"drain", "drain_failed; the agent is still running"}
	}
	if a.afterDrain != nil {
		a.afterDrain()
	}
	if ctx.Err() != nil {
		return ErrInterrupted
	}
	// Stopping runs the unit's stop, which stops Hermes cleanly and clears the drain marker.
	if err := a.systemctl("disable", "--now", a.Unit()); err != nil {
		return Failure{"stop", "vm_unit_stop_failed"}
	}
	draining = false
	// A VM that ran outside its unit is still up; an already stopped one makes this fail, and
	// the wait below is the proof.
	a.Runner.Output(ctx, msb.Call{Args: stopArgs(a.Name), Timeout: 3 * time.Minute})
	deadline := time.Now().Add(a.Timing.StopWait)
	for !a.vmStopped(ctx) {
		if time.Now().After(deadline) {
			return Failure{"stop", "vm_still_running"}
		}
		if err := sleep(ctx, a.Timing.StopEvery); err != nil {
			return err
		}
	}
	a.Printer.Print("stop", progress.OK, "Stopped; boot will not start it")
	return nil
}

// quietCancel clears a drain this command engaged, printing only if that fails; a VM that is not
// running has none. It runs detached from the terminal, so a second Ctrl+C cannot cut it short.
func (a *Agent) quietCancel() {
	quiet := *a
	quiet.Runner.Detached = true
	quiet.Printer = &progress.Printer{Agent: a.Printer.Agent,
		Out: discard{}, Err: discard{}, Now: a.Printer.Now}
	if err := quiet.CancelDrain(context.Background()); err != nil {
		a.Printer.Print("drain", progress.Failed, "Could not clear the drain marker. Run: troupe drain "+a.Name+" --cancel")
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// SelfTest sends a new agent one model turn through its own Hermes and provider (the selftest
// guest job, judged on transport only) and shows the reply. A failure names the likely cause;
// the agent stays as it is.
func (a *Agent) SelfTest(ctx context.Context) error {
	a.Printer.Print("self-test", progress.Started, "Sending one message through the agent's model provider")
	result, err := a.call(ctx, 12*time.Minute, "selftest")
	if errors.Is(err, ErrInterrupted) {
		return err
	}
	if result["status"] == "passed" {
		reply, _ := result["reply"].(string)
		a.Printer.Print("self-test", progress.OK, a.Printer.Agent+" answered: "+Printable(reply))
		// A Slack agent is checked end to end only by a person writing to it there.
		if a.Slack {
			a.Printer.Print("self-test", progress.Info, "Say hi in Slack: its manager sends @"+a.Printer.Agent+
				" a DM; it should answer there (in this terminal: troupe chat "+a.Name+")")
		} else {
			a.Printer.Print("self-test", progress.Info, "Talk to it: troupe chat "+a.Name)
		}
		return nil
	}
	class := "selftest_failed"
	if result != nil {
		class = Plain(result["class"])
	}
	hint := map[string]string{
		"key_rejected":         "the provider refused the agent's key; set it again with troupe secret set " + a.Name + " SERVICE",
		"network_unreachable":  "the agent's VM could not reach its provider",
		"timeout":              "the provider did not answer in time",
		"provider_failed":      "the provider failed the turn",
		"usage_record_invalid": "the turn did not complete with the configured model",
	}[class]
	if hint == "" {
		hint = "the turn failed"
	}
	return Failure{"self-test", class + "; " + hint + ". The agent is created; troupe chat " + a.Name + " once it is fixed"}
}

// Printable is text from inside a VM made safe for a terminal: one line, printable ASCII only,
// everything else escaped, as the logs are (a compromised agent could otherwise send control
// codes, and UTF-8 continuation bytes are C1 controls to an 8-bit terminal).
func Printable(text string) string {
	var b strings.Builder
	for _, r := range strings.Join(strings.Fields(text), " ") {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, "\\u%04x", r)
		}
	}
	return b.String()
}

// Terminal is the operator's terminal, for a session in the agent's VM.
type Terminal struct{ In, Out, Err *os.File }

// attach runs a command in the running agent's VM on the operator's terminal. Unlike every other
// exec, its bytes reach the terminal raw: it is the operator's own session with the agent. A
// stopped agent is refused, because msb exec would boot its VM behind troupe.
func (a *Agent) attach(ctx context.Context, step string, ended error, t Terminal, command []string) error {
	records, err := a.Runner.Inventory(ctx)
	if err != nil {
		return Failure{step, "inventory_unreadable"}
	}
	if records[a.Name].Status != "running" || !UnitUp(a.Name) {
		return Failure{step, "not_running; start it first: troupe start " + a.Name}
	}
	g := msb.Guest{Name: a.Name, Workdir: "/home/agent/workspace", Command: command}
	if err := a.Runner.Attach(ctx, g, t.In, t.Out, t.Err); err != nil {
		return ended
	}
	return nil
}

// Chat opens Hermes's own chat with the agent, in the profile its kit names ("": the default one).
func (a *Agent) Chat(ctx context.Context, profile string, t Terminal) error {
	command := []string{"/home/agent/.local/bin/hermes"}
	if profile != "" {
		command = append(command, "-p", profile)
	}
	return a.attach(ctx, "chat", Failure{"chat", "chat_ended_with_an_error"}, t, append(command, "--tui"))
}

// WhatsAppTool is the kit tool that links an agent to WhatsApp; a kit without it has none.
const WhatsAppTool = "whatsapp-link.py"

// ErrNotLinked: the steps ended, or were stopped, before the agent was linked.
var ErrNotLinked = errors.New("not linked")

// LinkWhatsApp runs the kit's own steps that link the agent to WhatsApp, on the operator's terminal.
// They stop the gateway meanwhile; when they end early it is started here, since a closed terminal
// kills them in the VM with no chance to do it themselves.
func (a *Agent) LinkWhatsApp(ctx context.Context, t Terminal) error {
	err := a.attach(ctx, "whatsapp", ErrNotLinked, t, guest.Tool(WhatsAppTool))
	if errors.Is(err, ErrNotLinked) {
		quiet := *a
		quiet.Runner.Detached = true
		if quiet.gatewayStart(context.Background()) != nil {
			return Failure{"whatsapp", "not_linked, and gateway_start_failed; run: troupe start " + a.Name}
		}
	}
	return err
}
