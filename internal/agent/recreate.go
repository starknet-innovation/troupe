package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/starknet-innovation/troupe/internal/guest"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/secret"
)

// RecreateOptions is what a recreate needs beyond the agent.
type RecreateOptions struct {
	// Create is an agent's first creation: there is no VM to remove, and an agent that ever
	// existed is refused.
	Create  bool
	Kit     *Kit
	Secrets *secret.Store
	// Units fails when the installed host unit differs from troupe's.
	Units func() error
	// CollectorTimer is a host timer whose job execs into VMs, stopped for the whole run and
	// started again after ("": none).
	CollectorTimer string
	// Timezone is the owner's, by its IANA name, for the kit's setup ("": unknown).
	Timezone string
}

// transaction is one recreate's receipts, kept across interrupted runs.
type transaction struct {
	base, current, completed string
}

func (t transaction) file(name string) string { return filepath.Join(t.current, name) }

func (t transaction) has(name string) bool {
	info, err := os.Stat(t.file(name))
	return err == nil && info.Size() > 0
}

// StateRoot holds every agent's transaction folders.
func (a *Agent) stateRoot() string {
	if a.State != "" {
		return a.State
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "sandbox-replacements")
}

// Receipt fields every reader relies on.
type preflightReceipt struct {
	RecordedAt   string `json:"recorded_at"`
	Agent        string `json:"agent"`
	OldID        string `json:"old_id"`
	TargetHermes string `json:"target_hermes"`
	Mode         string `json:"mode"`
	SeedSHA      string `json:"seed_sha256"`
	Declarations string `json:"declarations_sha256"`
	Create       bool   `json:"create"`
}

type recreation struct {
	*Agent
	o              RecreateOptions
	label          string // the run's progress name: create or recreate
	t              transaction
	pre            preflightReceipt
	stoppedGateway bool
	// gatewayWasUp: the gateway was up when this run stopped it, so recovery may start it again.
	gatewayWasUp bool
	paused       bool
	// A migrate's backup: taken by this run, its state archive's hash and Hermes commit.
	snapshotFresh     bool
	backupSHA, commit string
	// built: this run proved the VM's image builds.
	built bool
}

const mode = "recreate"

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Recreate deletes the agent's VM and creates a fresh one from its kit and seeds, with its
// keys declared again, its kit's setup run and its gateway started. Every step leaves a
// receipt, so an interrupted run resumes where it stopped. Before the VM is removed a failure
// starts the old gateway again; after, nothing is restored or recreated automatically.
func (a *Agent) Recreate(ctx context.Context, o RecreateOptions) (err error) {
	r := &recreation{Agent: a, o: o}
	base := filepath.Join(a.stateRoot(), a.Name)
	r.t = transaction{base: base, current: filepath.Join(base, "reseed", "current"),
		completed: filepath.Join(base, "reseed", "completed")}
	verb := "Resetting"
	r.label = "reset"
	if o.Create {
		verb, r.label = "Creating", "create"
	}
	a.Printer.Print(r.label, progress.Started, fmt.Sprintf("%s %s's VM from its kit and seeds", verb, a.Printer.Agent))
	s, err := a.begin(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	defer func() {
		r.finish(&err)
		if err != nil && ctx.Err() != nil {
			err = ErrInterrupted
		}
	}()
	if err := r.preflight(ctx); err != nil {
		return err
	}
	records, err := a.Runner.Inventory(ctx)
	if err != nil {
		return Failure{"preflight", "inventory_unreadable"}
	}
	current := records[a.Name]
	switch {
	case current.ID != "" && current.ID == r.pre.OldID:
		if err := r.step(ctx, "removal", r.remove); err != nil {
			return err
		}
		if err := r.step(ctx, "creation", r.create); err != nil {
			return err
		}
	case current.ID == "":
		// Creation needs both the removal authorization and the removal's receipt.
		if err := r.step(ctx, "creation", r.create); err != nil {
			return err
		}
	default:
		var cutover struct {
			NewID string `json:"new_id"`
		}
		if !r.unfinished(current.ID) && (!readReceipt(r.t.file("cutover.json"), &cutover) || cutover.NewID != current.ID) {
			return Failure{r.label, "unexpected_vm_identity"}
		}
		// A VM whose creation did not reach its first start is not kept: what made a step fail
		// may be in the VM as created (its image, its secrets), which is fixed only by building
		// it again, and that is quick.
		if !r.t.has("activation-attempted.json") {
			if err := r.step(ctx, "creation", func(ctx context.Context) error {
				if err := r.discard(ctx); err != nil {
					return err
				}
				return r.create(ctx)
			}); err != nil {
				return err
			}
		}
	}
	if r.t.has("activation-attempted.json") {
		if err := r.resumeActivation(ctx); err != nil {
			return err
		}
	} else {
		// The host unit takes the VM over, here, where a resumed run passes too.
		if err := r.adopt(ctx, "creation"); err != nil {
			return err
		}
		if err := r.scope(ctx); err != nil {
			return err
		}
		r.Printer.Print("creation", progress.Info, "The new VM is running")
		if err := r.initialize(ctx); err != nil {
			return err
		}
	}
	return r.finalize(ctx)
}

// Check proves now, changing nothing but the host's build cache, that a reset would pass its
// preflight: the keys, the unit, the VM and that the VM's image builds, or for an open
// transaction its recorded inputs. It takes no sudo, lock or receipt, pauses nothing and never
// execs into the VM, so a tool can ask before it does anything a refused reset would undo
// badly. The reset itself checks everything again.
func (a *Agent) Check(ctx context.Context, o RecreateOptions) error {
	r := &recreation{Agent: a, o: o}
	base := filepath.Join(a.stateRoot(), a.Name)
	r.t = transaction{base: base, current: filepath.Join(base, "reseed", "current"),
		completed: filepath.Join(base, "reseed", "completed")}
	a.Printer.Print("check", progress.Started, "Proving a reset would pass its preflight; nothing changes")
	if err := r.check(ctx); err != nil {
		return err
	}
	a.Printer.Print("check", progress.OK, "A reset would pass its preflight now")
	return nil
}

func (r *recreation) check(ctx context.Context) error {
	if os.Geteuid() == 0 {
		return Failure{"check", "run_as_your_own_user"}
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return Failure{"check", "docker_cli_missing"}
	}
	if _, err := os.Stat(filepath.Join(r.t.base, "current")); err == nil {
		return Failure{"check", "other_maintenance_pending"}
	}
	if err := r.o.Secrets.Sources(); err != nil {
		return Failure{"check", "secret_" + err.Error() + "; troupe secret check " + r.Name}
	}
	if err := r.o.Units(); err != nil {
		return Failure{"check", "units_not_installed: " + err.Error()}
	}
	records, err := r.Runner.Inventory(ctx)
	if err != nil {
		return Failure{"check", "inventory_unreadable"}
	}
	// An open transaction resumes from its receipts: its recorded inputs must still hold.
	if readReceipt(r.t.file("preflight.json"), &r.pre) && !r.t.has("finalized.json") {
		if r.pre.Create {
			return Failure{"check", "open_creation; run troupe create " + r.Name}
		}
		if r.pre.Mode != mode || r.pre.Agent != r.Name {
			return Failure{"check", "receipt_from_another_transaction"}
		}
		return r.validateInputs()
	}
	if _, exists := records[r.Name]; !exists {
		return Failure{"check", "vm_missing; troupe create makes an agent's first VM"}
	}
	return r.prebuild(ctx, "check")
}

// step prints a phase's start and end around it.
func (r *recreation) step(ctx context.Context, name string, run func(context.Context) error) error {
	r.Printer.Print(name, progress.Started, "")
	if err := run(ctx); err != nil {
		return err
	}
	r.Printer.Print(name, progress.OK, "")
	return nil
}

// preflight changes nothing in the VM: it proves the host, the secrets, the kits and the seeds, archives a finished earlier run and records (or resumes) this one.
func (r *recreation) preflight(ctx context.Context) error {
	r.Printer.Print("preflight", progress.Started, "")
	if os.Geteuid() == 0 {
		return Failure{"preflight", "run_as_your_own_user"}
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return Failure{"preflight", "docker_cli_missing"}
	}
	// A replacement's open transaction lives beside this one; they never interleave.
	if _, err := os.Stat(filepath.Join(r.t.base, "current")); err == nil {
		return Failure{"preflight", "other_maintenance_pending"}
	}
	if err := r.o.Secrets.Sources(); err != nil {
		return Failure{"preflight", "secret_" + err.Error() + "; troupe secret check " + r.Name}
	}
	if err := r.o.Units(); err != nil {
		return Failure{"preflight", "units_not_installed: " + err.Error()}
	}
	if err := r.archivePrevious(); err != nil {
		return err
	}
	// A resumed run logs beside its receipts; a new one opens its folder only once its
	// preflight has passed, so a refused run leaves nothing that blocks the next one.
	if _, err := os.Stat(r.t.current); err == nil {
		if err := r.open(); err != nil {
			return err
		}
	}
	if err := r.pauseCollector(ctx); err != nil {
		return err
	}
	if r.o.Create {
		if err := r.createPreflight(ctx); err != nil {
			return err
		}
	}
	if !readReceipt(r.t.file("preflight.json"), &r.pre) {
		if err := r.recordPreflight(ctx); err != nil {
			return err
		}
	}
	if r.pre.Create && !r.o.Create {
		return Failure{"preflight", "open_creation; run troupe create " + r.Name}
	}
	if r.pre.Mode != mode || r.pre.Agent != r.Name {
		return Failure{"preflight", "receipt_from_another_transaction"}
	}
	if err := r.validateInputs(); err != nil {
		return err
	}
	if err := r.prebuildBeforeRemoval(ctx); err != nil {
		return err
	}
	r.Printer.Print("preflight", progress.OK, "")
	return nil
}

// open creates the transaction's folder and sends native output to its log.
func (r *recreation) open() error {
	if err := os.MkdirAll(r.t.current, 0o700); err != nil {
		return err
	}
	os.Chmod(r.t.base, 0o700)
	r.Runner.Log = r.t.file("native.log")
	return nil
}

// archivePrevious moves a finished run to completed/, keeps an open one for resuming, and
// removes an empty folder.
func (r *recreation) archivePrevious() error {
	entries, err := os.ReadDir(r.t.current)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var finalized struct {
		At string `json:"finalized_at"`
	}
	switch {
	case readReceipt(r.t.file("finalized.json"), &finalized):
		return r.moveToCompleted(finalized.At)
	case len(entries) > 0:
		r.Printer.Print("preflight", progress.Info, "Resuming the open transaction at "+r.t.current)
		return nil
	}
	return os.Remove(r.t.current)
}

var stamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)

func (r *recreation) moveToCompleted(at string) error {
	if !stamp.MatchString(at) {
		return Failure{"receipts", "invalid_finalized_timestamp"}
	}
	if err := os.MkdirAll(r.t.completed, 0o700); err != nil {
		return err
	}
	destination := filepath.Join(r.t.completed, at)
	if _, err := os.Stat(destination); err == nil {
		return Failure{"receipts", "completed_destination_exists"}
	}
	return os.Rename(r.t.current, destination)
}

// createPreflight allows a first creation only for an agent that never existed: any completed
// recreate or replacement refuses it (so a missing agent is never recreated by mistake), as do
// an existing VM and earlier receipts; an open creation resumes.
func (r *recreation) createPreflight(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(r.t.base, "completed")); err == nil {
		return Failure{"preflight", "create_refused_agent_existed_before"}
	}
	var pre preflightReceipt
	if readReceipt(r.t.file("preflight.json"), &pre) {
		if !pre.Create {
			return Failure{"preflight", "create_refused_open_recreate"}
		}
		return nil
	}
	if _, err := os.Stat(r.t.completed); err == nil {
		return Failure{"preflight", "create_refused_agent_existed_before"}
	}
	if r.t.has("cutover.json") || r.t.has("activation-attempted.json") {
		return Failure{"preflight", "create_refused_earlier_receipts"}
	}
	records, err := r.Runner.Inventory(ctx)
	if err != nil {
		return Failure{"preflight", "inventory_unreadable"}
	}
	if _, exists := records[r.Name]; exists {
		return Failure{"preflight", "create_refused_vm_exists"}
	}
	return nil
}

// prebuild proves the VM's image builds, into the host's build cache only: a kit this machine
// can no longer read, or seeds that do not build, fail here, while the old VM still runs, and
// the creation after the removal finds every layer cached.
func (r *recreation) prebuild(ctx context.Context, step string) error {
	r.Printer.Print(step, progress.Info, "Building "+r.Printer.Agent+"'s VM image into the build cache")
	if err := r.build(ctx, step, false); err != nil {
		return err
	}
	r.built = true
	return nil
}

// prebuildBeforeRemoval builds the image again when a resumed run has not removed the old VM
// yet: the cache an earlier run filled may be gone, and a failure must still come before the
// removal.
func (r *recreation) prebuildBeforeRemoval(ctx context.Context) error {
	if r.built || r.t.has("removed.json") {
		return nil
	}
	return r.prebuild(ctx, "preflight")
}

// recordPreflight proves everything before the first change and records it.
func (r *recreation) recordPreflight(ctx context.Context) error {
	records, err := r.Runner.Inventory(ctx)
	if err != nil {
		return Failure{"preflight", "inventory_unreadable"}
	}
	record, exists := records[r.Name]
	pre := preflightReceipt{RecordedAt: now(), Agent: r.Name, Mode: mode,
		Create: r.o.Create, TargetHermes: r.o.Kit.Hermes,
		SeedSHA: r.o.Kit.ManifestSHA(), Declarations: r.o.Kit.Declarations}
	if r.o.Create {
		if exists {
			return Failure{"preflight", "create_refused_vm_exists"}
		}
		pre.OldID = "absent"
	} else {
		if !exists {
			return Failure{"preflight", "vm_missing; troupe create makes an agent's first VM"}
		}
		pre.OldID = record.ID
		// The image is proven before the old VM goes; a creation has no old VM to protect.
		if err := r.prebuild(ctx, "preflight"); err != nil {
			return err
		}
	}
	// The kit's own seed rules, run in the current VM before any downtime when it is running
	// (a stopped one is never booted for this). Only advisory: that VM is the agent's. The new
	// VM runs the full check again before the first start.
	if !r.o.Create && r.o.Kit.SeedCheck != nil && record.Status == "running" && !r.vmStopped(ctx) {
		if err := r.kitTool(ctx, "preflight", r.o.Kit.SeedCheck, "validate", nil); err != nil {
			return err
		}
	}
	if err := r.open(); err != nil {
		return err
	}
	if err := writeFile(r.t.file("seed-manifest.json"), r.o.Kit.Manifest); err != nil {
		return err
	}
	// The seeds' bytes too: what later updates and harvests measure the agent's edits against.
	for _, seed := range r.o.Kit.Seeds {
		target := r.t.file(seed.Name)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := writeFile(target, seed.Data); err != nil {
			return err
		}
	}
	if r.o.Create {
		// Nothing to remove: record the creation in place of the removal receipts.
		if err := writeReceipt(r.t.file("removal-authorized.json"), map[string]any{"mode": mode, "old_id": "absent",
			"create": true}); err != nil {
			return err
		}
		if err := writeReceipt(r.t.file("removed.json"), map[string]any{"mode": mode, "old_id": "absent",
			"removed_at": now(), "create": true}); err != nil {
			return err
		}
	}
	// preflight.json appears only complete, after the receipts above: an interrupted
	// preflight simply runs again.
	if err := writeReceipt(r.t.file("preflight.json"), pre); err != nil {
		return err
	}
	r.pre = pre
	return nil
}

// validateInputs refuses a resumed run whose seeds or declarations (the agent's record and its
// kit's, so the pinned kit version too) changed.
func (r *recreation) validateInputs() error {
	switch {
	case r.pre.SeedSHA != r.o.Kit.ManifestSHA():
		return Failure{"preflight", "seeds_changed"}
	case r.pre.Declarations != r.o.Kit.Declarations:
		return Failure{"preflight", "declarations_changed"}
	}
	return nil
}

// remove drains the old gateway, stops the VM through its unit, rechecks its identity and
// removes it.
func (r *recreation) remove(ctx context.Context) error {
	if r.t.has("cutover.json") || r.t.has("activation-attempted.json") {
		return Failure{"removal", "unexpected_original_identity"}
	}
	if err := r.sameVM(ctx, r.pre.OldID, "removal"); err != nil {
		return err
	}
	if err := r.o.Secrets.Sources(); err != nil {
		return Failure{"removal", "secret_" + err.Error()}
	}
	// Current work finishes first; on failure the gateway keeps running.
	if err := r.Drain(ctx, 60); err != nil {
		if errors.Is(err, ErrInterrupted) {
			return err
		}
		return Failure{"removal", "drain_failed; the agent is still running"}
	}
	// Recovery starts the agent again only when it was up (or starting) right here: an agent
	// the operator had stopped stays stopped, as its VM would otherwise boot. Read live, not
	// from the receipt, because a resumed run follows whatever happened in between.
	r.gatewayWasUp = r.up(ctx)
	r.stoppedGateway = true
	// The unit's stop stops the gateway through the VM's systemd, then shuts the VM down.
	if err := r.systemctl("stop", r.Unit()); err != nil {
		return Failure{"removal", "vm_unit_stop_failed"}
	}
	if err := writeReceipt(r.t.file("removal-authorized.json"), map[string]any{"mode": mode, "old_id": r.pre.OldID}); err != nil {
		return err
	}
	// A VM that ran outside its unit is still up; an already stopped one makes this fail, and
	// the wait below is the proof.
	r.Runner.Output(ctx, msb.Call{Args: stopArgs(r.Name), Timeout: 3 * time.Minute})
	if err := r.waitGone(ctx, false); err != nil {
		return err
	}
	// Recheck the identity immediately before removal, not only before the drain.
	if err := r.sameVM(ctx, r.pre.OldID, "removal"); err != nil {
		return err
	}
	return r.removeOld(ctx)
}

// removeOld removes the old VM, whose removal is authorized, and records that it is gone. What
// msb lists afterwards is the proof, not how the call ended.
func (r *recreation) removeOld(ctx context.Context) error {
	if r.removeVM() != nil && r.sameVM(ctx, r.pre.OldID, "removal") == nil {
		return Failure{"removal", "removal_failed"}
	}
	if err := r.waitGone(ctx, true); err != nil {
		return err
	}
	return r.recordRemoved()
}

func (r *recreation) recordRemoved() error {
	return writeReceipt(r.t.file("removed.json"), map[string]any{"mode": r.pre.Mode, "old_id": r.pre.OldID,
		"backup_sha256": r.backupSHA, "removed_at": now()})
}

// vacant proves the new VM may be created, for a reset and a move alike: this run authorized the
// removal of the old VM (a move, with this very backup), no VM of the name is left, and no
// gateway was ever started in one this run created. A run stopped between the removal and its
// receipt left none: the authorization and the VM's absence are what it would have recorded.
func (r *recreation) vacant(ctx context.Context) error {
	var removed struct {
		OldID string `json:"old_id"`
	}
	if !r.authorized() {
		return Failure{"creation", "removal_not_authorized"}
	}
	if r.t.has("activation-attempted.json") {
		return Failure{"creation", "new_vm_missing_after_its_first_start"}
	}
	records, err := r.Runner.Inventory(ctx)
	if err != nil {
		return r.orInterrupted(ctx, Failure{"creation", "inventory_unreadable"})
	}
	if _, exists := records[r.Name]; exists || !msb.Gone(r.Name) {
		return Failure{"creation", "unexpected_vm"}
	}
	if !readReceipt(r.t.file("removed.json"), &removed) || removed.OldID != r.pre.OldID {
		if err := r.recordRemoved(); err != nil {
			return err
		}
	}
	return r.forget()
}

// authorized: this run's receipts authorize the removal of the old VM, a move's only with the
// backup in hand.
func (r *recreation) authorized() bool {
	var a struct {
		OldID     string `json:"old_id"`
		BackupSHA string `json:"backup_sha256"`
	}
	return readReceipt(r.t.file("removal-authorized.json"), &a) && a.OldID == r.pre.OldID && a.BackupSHA == r.backupSHA
}

func (r *recreation) sameVM(ctx context.Context, id, step string) error {
	records, err := r.Runner.Inventory(ctx)
	if err != nil {
		return Failure{step, "inventory_unreadable"}
	}
	if records[r.Name].ID != id {
		return Failure{step, "vm_identity_changed"}
	}
	return nil
}

// waitGone waits until no VM process is left, and with absent, until msb lists no such VM.
func (r *recreation) waitGone(ctx context.Context, absent bool) error {
	deadline := time.Now().Add(r.Timing.StopWait)
	for {
		records, err := r.Runner.Inventory(ctx)
		_, listed := records[r.Name]
		if err == nil && (!absent || !listed) && (absent || records[r.Name].Status != "running") && msb.Gone(r.Name) {
			return nil
		}
		if time.Now().After(deadline) {
			if absent {
				return Failure{"removal", "removal_unproven"}
			}
			return Failure{"removal", "vm_still_running"}
		}
		if err := sleep(ctx, r.Timing.StopEvery); err != nil {
			return err
		}
	}
}

// create creates the new VM from the agent's record once the old one's removal is proven.
func (r *recreation) create(ctx context.Context) error {
	if err := r.vacant(ctx); err != nil {
		return err
	}
	if err := r.o.Secrets.Sources(); err != nil {
		return Failure{"creation", "secret_" + err.Error()}
	}
	return r.provision(ctx, "creation")
}

// initialize checks the new VM, sets up Slack and the kit, then starts the gateway for the
// first time.
func (r *recreation) initialize(ctx context.Context) error {
	var cutover struct {
		NewID string `json:"new_id"`
	}
	if !readReceipt(r.t.file("cutover.json"), &cutover) {
		return Failure{"fresh_checks", "cutover_receipt_missing"}
	}
	var seeds struct {
		NewID  string `json:"new_id"`
		Status string `json:"status"`
	}
	if !readReceipt(r.t.file("seeds.json"), &seeds) {
		if err := r.step(ctx, "fresh checks", r.fresh); err != nil {
			return err
		}
		if err := writeReceipt(r.t.file("seeds.json"), map[string]any{"new_id": cutover.NewID, "status": "passed"}); err != nil {
			return err
		}
	} else if seeds.NewID != cutover.NewID || seeds.Status != "passed" {
		return Failure{"fresh_checks", "seed_receipt_identity_mismatch"}
	}
	if r.o.Kit.Slack != nil {
		if err := r.step(ctx, "Slack", r.slackSetup); err != nil {
			return err
		}
	}
	if r.o.Kit.Setup != nil {
		if err := r.step(ctx, "setup", func(ctx context.Context) error {
			request, _ := json.Marshal(map[string]string{"agent": r.Name, "timezone": r.o.Timezone})
			return r.kitTool(ctx, "setup", r.o.Kit.Setup, "run", request)
		}); err != nil {
			return err
		}
	}
	return r.step(ctx, "start", func(ctx context.Context) error {
		if err := writeReceipt(r.t.file("activation-attempted.json"), map[string]any{"new_id": cutover.NewID, "attempted_at": now()}); err != nil {
			return err
		}
		// The host unit, which already runs the VM, starts it at boot from here on; the gateway
		// is a service in the VM, enabled and started through the VM's systemd.
		if err := r.systemctl("enable", r.Unit()); err != nil {
			return Failure{"start", "vm_unit_enable_failed"}
		}
		if err := r.gatewayStart(ctx); err != nil {
			return r.orInterrupted(ctx, Failure{"start", "gateway_start_failed"})
		}
		if err := r.ready(ctx, cutover.NewID); err != nil {
			return err
		}
		r.stoppedGateway = false
		return nil
	})
}

// fresh proves the new VM holds nothing from before and matches its declarations and seeds.
func (r *recreation) fresh(ctx context.Context) error {
	k := r.o.Kit
	request, _ := json.Marshal(map[string]any{"cpus": k.CPUs, "memory_gib": k.MemoryGiB, "config_sha256": k.ConfigSHA,
		"root_gib": k.RootGiB, "docker_gib": k.DockerGiB, "runtime_mounts": []string{runtimeMount}})
	out, err := guest.RunRequest(ctx, r.Runner, 5*time.Minute, r.Name, request, "fresh")
	if ctx.Err() != nil {
		return ErrInterrupted
	}
	var result map[string]any
	json.Unmarshal(lastLine(out), &result)
	if err != nil || result["status"] != "passed" {
		return Failure{"fresh_checks", Plain(result["class"])}
	}
	if k.SeedCheck != nil {
		return r.kitTool(ctx, "fresh_checks", k.SeedCheck, "check", nil)
	}
	return nil
}

// kitTool runs one of the kit's tools in the VM with the composed seeds beside it. Its
// output, which carries kit diagnostics and never a secret, goes to the private log.
func (r *recreation) kitTool(ctx context.Context, step string, tool *guest.File, action string, request []byte) error {
	name := strings.TrimPrefix(tool.Name, "kit/")
	out, err := guest.RunFiles(ctx, r.Runner, 10*time.Minute, r.Name, request, r.o.Kit.kitFiles(tool), "kit", name, action)
	if ctx.Err() != nil {
		return ErrInterrupted
	}
	var result map[string]any
	json.Unmarshal(lastLine(out), &result)
	if log, logErr := openLog(r.Runner.Log); logErr == nil {
		fmt.Fprintf(msb.LogWriter(log), "--- %s %s\n%v\n", name, action, result["output"])
		log.Close()
	}
	if err != nil || result["status"] != "passed" {
		return Failure{step, strings.TrimSuffix(name, ".py") + "_" + action + "_failed: " + Plain(result["class"])}
	}
	return nil
}

// slackSetup authenticates both tokens, which the job reads from the VM's environment (each
// holds its placeholder there, and msb swaps the key in on Slack's hosts); at a creation it also
// proves the scopes and the permission boundary. A move keeps the Slack app and tokens the
// creation proved, so its setup checks the VM only (the guest's "move").
func (r *recreation) slackSetup(ctx context.Context) error {
	declared := 0
	for _, svc := range r.o.Secrets.Services {
		if svc.Env == "SLACK_BOT_TOKEN" || svc.Env == "SLACK_APP_TOKEN" {
			declared++
		}
	}
	if declared != 2 {
		return Failure{"Slack", "slack_tokens_not_among_the_agents_keys"}
	}
	action := "setup"
	if r.pre.Mode == migrateMode {
		action = "move"
	}
	out, err := guest.RunRequest(ctx, r.Runner, 5*time.Minute, r.Name, r.o.Kit.slackRequest(), "slack", action)
	if ctx.Err() != nil {
		return ErrInterrupted
	}
	var result map[string]any
	json.Unmarshal(lastLine(out), &result)
	if err != nil || result["status"] != "passed" {
		return Failure{"Slack", Plain(result["class"])}
	}
	// The agent's first setup learned its workspace (the bot token's): record it.
	if r.o.Kit.Slack.Team == "" {
		team, _ := result["team"].(string)
		if err := r.o.Kit.recordWorkspace(team); err != nil {
			return Failure{"Slack", "slack_workspace_not_recorded"}
		}
		r.Printer.Print("Slack", progress.Info, "Pinned to the Slack workspace "+team)
	}
	return nil
}

// ready proves the started gateway is this VM's, running (with Slack connected for Slack
// kits) and was not restarted while being checked.
func (r *recreation) ready(ctx context.Context, newID string) error {
	if err := r.sameVM(ctx, newID, "start"); err != nil {
		return err
	}
	before, err := r.gateway(ctx)
	if err != nil || !before.Active {
		return r.orInterrupted(ctx, Failure{"start", "gateway_not_active"})
	}
	if err := r.waitReady(ctx); err != nil {
		return err
	}
	// The VM was proven above and the run holds its lock; the unchanged signature of the
	// gateway's service shows nothing restarted it meanwhile.
	if after, err := r.gateway(ctx); err != nil || !after.Active || after.signature() != before.signature() {
		return r.orInterrupted(ctx, Failure{"start", "gateway_restarted_during_readiness"})
	}
	check := "gateway_readiness"
	if r.Slack {
		check = "slack_readiness"
	}
	return writeReceipt(r.t.file("ready.json"), map[string]any{"mode": mode, "new_id": newID, "status": "passed",
		"check": check, "checked_at": now()})
}

// resumeActivation finishes a run interrupted after the first start was attempted.
func (r *recreation) resumeActivation(ctx context.Context) error {
	var cutover, activation struct {
		NewID string `json:"new_id"`
	}
	if !readReceipt(r.t.file("cutover.json"), &cutover) || !readReceipt(r.t.file("activation-attempted.json"), &activation) ||
		activation.NewID != cutover.NewID {
		return Failure{"start", "activation_identity_mismatch"}
	}
	// Enabled again too, as the first attempt did: an operator's troupe stop in between
	// disabled it, and the finished agent must start at boot.
	return r.step(ctx, "start", func(ctx context.Context) error {
		// An interrupted first start may have left the VM outside its unit.
		if err := r.adopt(ctx, "start"); err != nil {
			return err
		}
		if err := r.systemctl("enable", r.Unit()); err != nil {
			return Failure{"start", "vm_unit_enable_failed"}
		}
		if err := r.gatewayStart(ctx); err != nil {
			return r.orInterrupted(ctx, Failure{"start", "gateway_start_failed"})
		}
		return r.ready(ctx, cutover.NewID)
	})
}

// finalize restores the collector timer and files the receipts under completed/.
func (r *recreation) finalize(ctx context.Context) error {
	if err := r.restoreCollector(); err != nil {
		return Failure{r.label, "collector_restore_failed"}
	}
	var cutover struct {
		NewID string `json:"new_id"`
	}
	readReceipt(r.t.file("cutover.json"), &cutover)
	at := now()
	if err := writeReceipt(r.t.file("finalized.json"), map[string]any{"mode": mode, "new_id": cutover.NewID,
		"finalized_at": at, "restored_guest_state": false, "backed_up_guest_state": false, "slack_ready": r.Slack}); err != nil {
		return err
	}
	if err := r.moveToCompleted(at); err != nil {
		return err
	}
	r.Printer.Print(r.label, progress.OK, "Done. Receipts: "+filepath.Join(r.t.completed, at))
	return nil
}

// finish runs on every exit: it starts the old VM and its gateway again when the run stopped
// them and failed before anything was removed, and restores the collector timer.
func (r *recreation) finish(err *error) {
	quiet := *r.Agent
	quiet.Runner.Detached = true
	if *err != nil && r.stoppedGateway && r.gatewayWasUp && !r.t.has("removed.json") && !r.t.has("cutover.json") {
		records, listErr := quiet.Runner.Inventory(context.Background())
		if listErr == nil && r.pre.OldID != "" && records[r.Name].ID == r.pre.OldID {
			r.Printer.Print("recovery", progress.Info, "Nothing was removed")
			r.backUp()
		}
	}
	if *err != nil && r.paused {
		if restoreErr := r.restoreCollector(); restoreErr != nil {
			r.Printer.Print("recovery", progress.Info, "Starting the collector timer again is pending: the next troupe reset does it")
		}
	}
}

// Existed reports whether this machine holds any transaction record of an agent with this name
// (a create, recreate or migrate ever started): a new agent may not take the name while they remain.
func Existed(name string) bool {
	_, err := os.Lstat(filepath.Join((&Agent{}).stateRoot(), name))
	return err == nil
}

// Created reports whether a create or recreate of this agent ever completed.
func Created(name string) bool {
	entries, err := os.ReadDir(filepath.Join((&Agent{}).stateRoot(), name, "reseed", "completed"))
	return err == nil && len(entries) > 0
}

// Open reports whether a transaction of this agent (a migrate, or a create, recreate or reset)
// stopped partway and waits to be resumed.
func Open(name string) bool {
	for _, current := range []string{"current", filepath.Join("reseed", "current")} {
		if _, err := os.Lstat(filepath.Join((&Agent{}).stateRoot(), name, current)); err == nil {
			return true
		}
	}
	return false
}
