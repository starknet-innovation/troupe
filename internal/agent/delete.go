package agent

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/secret"
)

// Delete removes the agent entirely: it stops its VM without waiting for its work (that work
// is deleted too), removes the VM (its declared secrets go with it) and the image built for
// it, then troupe's local records of it (keys, receipts, recovery backups, update receipts,
// logs) and folder, the folder troupe wrote for it. Every step is idempotent: run again, it
// finishes the job.
func (a *Agent) Delete(ctx context.Context, folder string) error {
	a.Printer.Print("delete", progress.Started, "Removing "+a.Printer.Agent+" for good")
	s, err := a.begin(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	records, err := a.Runner.Inventory(ctx)
	if err != nil {
		return Failure{"delete", "inventory_unreadable"}
	}
	// No drain: whatever the agent is doing is deleted with it. Its unit is stopped first, so
	// systemd does not start the VM again while it goes; a template instance, disabling it
	// leaves nothing of it behind.
	if err := a.systemctl("disable", "--now", a.Unit()); err != nil {
		return Failure{"delete", "vm_unit_stop_failed"}
	}
	if _, exists := records[a.Name]; exists {
		if _, err := a.Runner.Output(ctx, msb.Call{Args: []string{"remove", "--force", a.Name}, Timeout: 5 * time.Minute}); err != nil {
			return Failure{"delete", "vm_remove_failed"}
		}
		deadline := time.Now().Add(2 * time.Minute)
		for {
			records, err := a.Runner.Inventory(ctx)
			if _, exists := records[a.Name]; err == nil && !exists {
				break
			}
			if time.Now().After(deadline) {
				return Failure{"delete", "vm_still_listed"}
			}
			if err := sleep(ctx, a.Timing.StopEvery); err != nil {
				return err
			}
		}
	}
	a.removeImage(ctx)
	state := filepath.Dir(a.stateRoot())
	for _, path := range []string{
		filepath.Join(secret.DefaultRoot(), a.Name),
		filepath.Join(state, a.Name+"-updates"),
		filepath.Join(state, "live-apply", a.Name),
		filepath.Dir(LogFile(a.Name, "x")),
		filepath.Join(a.stateRoot(), a.Name), // last: it holds the agent's maintenance lock
		folder,
	} {
		if path == "" {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return Failure{"delete", "local_state_remove_failed: " + path}
		}
	}
	a.Printer.Print("delete", progress.OK, a.Printer.Agent+" is gone and its name is free")
	a.Printer.Print("delete", progress.Info, "troupe cannot do this part: revoke the keys "+a.Name+
		" used at their providers, and delete its Slack app if it had one")
	return nil
}
