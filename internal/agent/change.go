package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/starknet-innovation/troupe/internal/guard"
	"github.com/starknet-innovation/troupe/internal/guest"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/secret"
)

// Sizes are a VM's CPUs, memory and disks.
type Sizes struct {
	CPUs, MemoryGiB, RootGiB, DockerGiB int
}

// offline applies a change that takes effect when the VM starts: it lets the agent's work
// finish and stops the VM through its unit, runs change on the stopped VM, and starts the agent
// again if it was up, waiting for its gateway. An agent that was stopped stays stopped. Once the
// stop began, an agent that was up is started again whatever happens: a change that failed, a
// stop that failed, an interruption.
func (a *Agent) offline(ctx context.Context, step string, change func() error) error {
	records, err := a.Runner.Inventory(ctx)
	if err != nil {
		return a.orInterrupted(ctx, Failure{step, "inventory_unreadable"})
	}
	if _, exists := records[a.Name]; !exists {
		return Failure{step, "vm_missing"}
	}
	wasUp, started := a.up(ctx), false
	if wasUp {
		a.Printer.Print(step, progress.Info, "Letting the current work finish, then stopping the VM")
		if err := a.Drain(ctx, 60); err != nil {
			if errors.Is(err, ErrInterrupted) {
				return err
			}
			return Failure{step, "drain_failed; the agent is still running"}
		}
		defer func() {
			if !started {
				a.backUp()
			}
		}()
		// The unit's stop stops the gateway through the VM's systemd, clears the drain and
		// shuts the VM down.
		if err := a.systemctl("stop", a.Unit()); err != nil {
			return a.orInterrupted(ctx, Failure{step, "vm_unit_stop_failed"})
		}
		// A VM that ran outside its unit is still up; an already stopped one makes this fail,
		// and the wait below is the proof.
		a.Runner.Output(ctx, msb.Call{Args: stopArgs(a.Name), Timeout: 3 * time.Minute})
		deadline := time.Now().Add(a.Timing.StopWait)
		for !a.vmStopped(ctx) {
			if time.Now().After(deadline) {
				return Failure{step, "vm_still_running"}
			}
			if err := sleep(ctx, a.Timing.StopEvery); err != nil {
				return err
			}
		}
	}
	changeErr := change()
	if ctx.Err() != nil {
		return ErrInterrupted
	}
	if wasUp {
		a.Printer.Print(step, progress.Info, "Starting the VM again and waiting for the gateway")
		if err := a.systemctl("start", a.Unit()); err != nil {
			return errors.Join(changeErr, Failure{step, "vm_unit_start_failed"})
		}
		started = true
		if err := a.settled(ctx); err != nil && changeErr == nil {
			return a.orInterrupted(ctx, Failure{step, "vm_services_not_ready"})
		}
		if err := a.waitReady(ctx); err != nil && changeErr == nil {
			return err
		}
	}
	return changeErr
}

// backUp starts an agent again that a command stopped, or tried to, and did not bring back. It
// runs detached from the terminal, so a second Ctrl+C cannot cut it short. adopt covers every
// state the stop can have been left in: not begun, under way, done, or a VM still up outside
// the unit.
func (a *Agent) backUp() {
	quiet := *a
	quiet.Runner.Detached = true
	if err := quiet.adopt(context.Background(), "recovery"); err != nil {
		a.Printer.Print("recovery", progress.Failed, a.Printer.Agent+" could not be started again. Run: troupe start "+a.Name)
		return
	}
	// A stop that never reached the gateway left it refusing work.
	if g, err := quiet.gateway(context.Background()); err == nil && g.Active {
		quiet.quietCancel()
	}
	a.Printer.Print("recovery", progress.Info, a.Printer.Agent+" is starting again")
}

// Resize changes the VM's CPUs, memory and root disk in place: msb rewrites the stopped VM's
// configuration and grows its root disk, and both disks keep what they hold. The Docker disk
// keeps its size: msb cannot resize a disk a VM owns. The sizes are then read back from msb
// and, when the agent runs, from inside the VM.
// record runs once msb holds the new sizes: it writes them to the agent's record.
func (a *Agent) Resize(ctx context.Context, from, to Sizes, record func() error) error {
	a.Printer.Print("resize", progress.Started, fmt.Sprintf("Giving %s %d CPUs, %d GiB of memory and a %d GiB disk, in place",
		a.Printer.Agent, to.CPUs, to.MemoryGiB, to.RootGiB))
	s, err := a.begin(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	if err := a.offline(ctx, "resize", func() error {
		args := []string{"modify", a.Name, "--cpus", fmt.Sprint(to.CPUs), "--max-cpus", fmt.Sprint(to.CPUs),
			"--memory", fmt.Sprintf("%dG", to.MemoryGiB), "--max-memory", fmt.Sprintf("%dG", to.MemoryGiB)}
		if to.RootGiB != from.RootGiB {
			args = append(args, "--root-disk", fmt.Sprintf("%dG", to.RootGiB))
		}
		if _, err := a.Runner.Output(ctx, msb.Call{Args: args, Timeout: 30 * time.Minute}); err != nil {
			return a.orInterrupted(ctx, Failure{"resize", "vm_modify_failed"})
		}
		records, err := a.Runner.Inventory(ctx)
		if vm := records[a.Name]; err != nil || vm.CPUs != to.CPUs || vm.MemoryMiB != to.MemoryGiB<<10 {
			return Failure{"resize", "sizes_not_recorded_by_msb"}
		}
		if err := record(); err != nil {
			return Failure{"resize", "the VM has its new sizes, but the agent's record could not be written: " + err.Error()}
		}
		return nil
	}); err != nil {
		return err
	}
	if records, err := a.Runner.Inventory(ctx); err == nil && records[a.Name].Status == "running" {
		request, _ := json.Marshal(map[string]any{"cpus": to.CPUs, "memory_gib": to.MemoryGiB, "root_gib": to.RootGiB,
			"docker_gib": to.DockerGiB, "runtime_mounts": []string{runtimeMount}})
		out, err := guest.RunRequest(ctx, a.Runner, 2*time.Minute, a.Name, request, "storage")
		var result map[string]any
		json.Unmarshal(lastLine(out), &result)
		if err != nil || result["status"] != "passed" {
			return a.orInterrupted(ctx, Failure{"resize", "sizes_not_seen_in_the_vm: " + Plain(result["class"])})
		}
		a.Printer.Print("resize", progress.OK, "Done; the VM runs with its new sizes and both disks kept what they held")
		return nil
	}
	a.Printer.Print("resize", progress.OK, "Done; the stopped VM has its new sizes and starts with them")
	return nil
}

// Rekey makes the VM use a service's key as the store holds it now. msb reads keys when a VM
// starts, so a running agent is restarted through its unit (its work finishes first); a
// service the VM does not have yet, or has for other hosts, is declared on the stopped VM
// first. No key passes through this call: the unit's own start reads them.
func (a *Agent) Rekey(ctx context.Context, svc secret.Service) error {
	s, err := a.begin(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	records, err := a.Runner.Inventory(ctx)
	if err != nil {
		return a.orInterrupted(ctx, Failure{"secret", "inventory_unreadable; the key is stored"})
	}
	record, exists := records[a.Name]
	if exists && a.awaitsRun(ctx, record.ID) {
		// A VM reads its keys only when it starts: stopped, it is started by that run.
		if err := a.systemctl("stop", a.Unit()); err != nil {
			return Failure{"secret", "vm_unit_stop_failed; the key is stored"}
		}
		a.Printer.Print("secret", progress.Info, "Stored; an earlier run stopped partway: run it again, and it goes on with this key")
		return nil
	}
	if !exists {
		a.Printer.Print("secret", progress.Info, "Stored; the agent's VM does not exist yet, and its creation declares the key")
		return nil
	}
	declared := SecretProblems(record, []secret.Service{svc})[svc.Name] == ""
	if declared && !UnitUp(a.Name) && record.Status != "running" {
		a.Printer.Print("secret", progress.Info, "Stored; the stopped VM reads it at its next start")
		return nil
	}
	if err := a.offline(ctx, "secret", func() error {
		if declared {
			return nil
		}
		if _, err := a.Runner.Output(ctx, msb.Call{Args: []string{"modify", a.Name, "--secret", svc.Secret()}, Timeout: 5 * time.Minute}); err != nil {
			return a.orInterrupted(ctx, Failure{"secret", "vm_modify_failed; the key is stored, the VM does not have the service"})
		}
		return nil
	}); err != nil {
		return err
	}
	a.Printer.Print("secret", progress.Info, "The VM uses the stored key from this start on")
	return nil
}

// awaitsRun reports whether only the run that stopped partway may bring this VM's gateway up: the
// VM is the one that run made and its gateway does not run yet, or a move authorized the removal
// of the old one, whose state is in its backup. Any other VM is an agent's like any other: the
// old one, which a run that failed before replacing it leaves at work, or a new one at work.
func (a *Agent) awaitsRun(ctx context.Context, id string) bool {
	if a.moving() {
		return true
	}
	for _, current := range []string{"current", filepath.Join("reseed", "current")} {
		t := transaction{current: filepath.Join(a.stateRoot(), a.Name, current)}
		var pre struct {
			OldID string `json:"old_id"`
		}
		if readReceipt(t.file("preflight.json"), &pre) && pre.OldID != id {
			g, err := a.gateway(ctx)
			return err == nil && !g.Active
		}
	}
	return false
}

// Busy reports whether another troupe command is changing an agent of this machine now.
func (a *Agent) Busy() bool {
	for _, path := range []string{filepath.Join(a.Paths.Pairs, "maintenance.lock"), filepath.Join(a.stateRoot(), a.Name, "maintenance.lock")} {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		lock, err := guard.AcquireFile(path)
		if err != nil {
			return true
		}
		lock.Release()
	}
	return false
}

// SecretProblems compares what msb holds for a VM with the services the agent has keys for: by
// service name, "" when the VM declares the service's variable for exactly its hosts, else
// what is wrong. A variable the VM declares that no service names is listed under its own name.
func SecretProblems(record msb.Record, services []secret.Service) map[string]string {
	if !record.Inspected {
		problems := map[string]string{}
		for _, svc := range services {
			problems[svc.Name] = "vm_unreadable"
		}
		return problems
	}
	held := map[string][]string{}
	for _, s := range record.Secrets {
		held[s.Env] = s.Hosts
	}
	problems := map[string]string{}
	for _, svc := range services {
		hosts, ok := held[svc.Env]
		delete(held, svc.Env)
		want, got := slices.Clone(svc.Hosts), slices.Clone(hosts)
		sort.Strings(want)
		sort.Strings(got)
		switch {
		case !ok:
			problems[svc.Name] = "not_declared_to_the_vm"
		case !slices.Equal(want, got):
			problems[svc.Name] = "declared_for_other_hosts"
		default:
			problems[svc.Name] = ""
		}
	}
	for env := range held {
		problems[env] = "declared_to_the_vm_without_a_service"
	}
	return problems
}
