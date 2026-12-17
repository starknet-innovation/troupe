package agent

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/registry"
)

func newMigrateRig(t *testing.T) *rig {
	r := newRig(t)
	r.agent.Command = "upgrade"
	// A host with plenty of room unless a test says otherwise.
	r.agent.Free = func(string) (int64, error) { return 1 << 50, nil }
	return r
}

func (r *rig) migrate() error {
	return r.agent.Migrate(r.ctx, r.opts)
}

func (r *rig) migration(name string) string {
	return filepath.Join(r.agent.State, "ada", "current", name)
}

func TestMigrateRunsEveryStepInOrder(t *testing.T) {
	r := newMigrateRig(t)
	if err := r.migrate(); err != nil {
		t.Fatalf("%v\n%s%s\ncalls:\n%s", err, r.out.String(), r.err.String(), r.calls())
	}
	// The image is proven to build before any downtime; the backup is taken with the gateway
	// stopped in the VM and the VM up, under its unit until the removal.
	r.order("systemctl stop collector.timer", "docker build cacheonly", "job slack channel", "job drain",
		"guest systemctl stop hermes-gateway.service", "job stop-gateway", "job gateway-stopped", "job backup make", "msb stream out",
		"job backup clean 0", "msb workspace export", "msb workspace check", "job gateway-stopped", "job gateway-stopped",
		"systemctl disable --now hermes-vm@ada.service", "msb remove --force ada", "created with keys",
		"systemctl start hermes-vm@ada.service", "job issuer ghcr.io", "job fresh",
		"job align 0123456789abcdef0123456789abcdef01234567", "msb stream in", "job restore", "msb workspace restore",
		"job slack move", "systemctl enable hermes-vm@ada.service", "guest systemctl enable --now hermes-gateway.service",
		"job ready --platform slack", "job selftest", "systemctl start collector.timer")
	before := r.calls()[:strings.Index(r.calls(), "msb remove")]
	if strings.Contains(before, "msb stop") || strings.Contains(before, "systemctl stop hermes-vm@") || strings.Contains(r.calls(), "BOOTED") {
		t.Fatalf("the VM was stopped before its backup was done:\n%s", before)
	}
	if out := r.out.String(); !strings.Contains(out, "Ada upgrade: started. Moving Ada into a new VM with its state") || !strings.Contains(out, "Ada upgrade: ok") {
		t.Fatalf("output:\n%s", out)
	}
	// A move checks the VM, not the Slack app: no scope or boundary probes (the guest's setup).
	if strings.Contains(r.calls(), "job slack setup") {
		t.Fatalf("a move ran the creation's Slack probes:\n%s", r.calls())
	}
	// No second backup after the move: the quiesced pre-move pair is the restore point.
	if strings.Count(r.calls(), "job backup make") != 1 {
		t.Fatalf("backups:\n%s", r.calls())
	}
	if strings.Contains(r.calls(), "kit setup.py") || strings.Contains(r.calls(), "seed-check") {
		t.Fatalf("a migrate ran the kit's creation steps:\n%s", r.calls())
	}
	// The long restore step says what it is doing.
	for _, line := range []string{"Ada restore: Updating Hermes in the new VM", "Ada restore: Restoring the workspace.", "Ada restore: Starting the gateway."} {
		if !strings.Contains(r.out.String(), line) {
			t.Fatalf("missing %q in:\n%s", line, r.out.String())
		}
	}
	if data, _ := os.ReadFile(filepath.Join(r.dir, "restored-workspace")); string(data) != "TARDATA\n" {
		t.Fatalf("restored workspace %q", data)
	}
	if updates, _ := filepath.Glob(filepath.Join(r.dir, "ada-updates", "*")); len(updates) != 0 {
		t.Fatalf("a second backup %v", updates)
	}
	done := r.completedMigrations()
	if len(done) != 1 {
		t.Fatalf("completed %v", done)
	}
	// The check's receipt: the selftest turn on this VM's gateway.
	data, _ := os.ReadFile(filepath.Join(r.agent.State, "ada", "completed", done[0], "live.json"))
	if !strings.Contains(string(data), `"execution_route":"selftest"`) || !strings.Contains(string(data), `"status":"passed"`) {
		t.Fatalf("live.json %s", data)
	}
}

func (r *rig) completedMigrations() []string {
	entries, _ := os.ReadDir(filepath.Join(r.agent.State, "ada", "completed"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestFailedBackupSetsTheAttemptAsideAndRestartsTheOriginal(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-backup-make", "")
	if err := r.migrate(); failureClass(err) != "planted_failure" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "msb remove") || strings.Contains(r.calls(), "systemctl stop hermes-vm@") {
		t.Fatalf("removed or stopped the VM after a failed backup:\n%s", r.calls())
	}
	r.order("guest systemctl stop hermes-gateway.service", "job backup make", "job drain cancel",
		"systemctl enable hermes-vm@ada.service", "guest systemctl enable --now hermes-gateway.service")
	if !strings.Contains(r.out.String(), "The old gateway is running again; nothing was removed") {
		t.Fatalf("output:\n%s", r.out.String())
	}
	if aborted, _ := os.ReadDir(filepath.Join(r.agent.State, "ada", "aborted")); len(aborted) != 1 {
		t.Fatalf("aborted %v", aborted)
	}
	if _, err := os.Stat(r.migration("")); err == nil {
		t.Fatal("the failed attempt stayed current")
	}
}

func TestFailedDrainNeverStopsTheGateway(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-drain", "")
	if err := r.migrate(); err == nil {
		t.Fatal("passed")
	}
	if strings.Contains(r.calls(), "guest systemctl stop") || strings.Contains(r.calls(), "systemctl stop hermes-vm@") || strings.Contains(r.calls(), "backup make") {
		t.Fatalf("stopped or backed up after a failed drain:\n%s", r.calls())
	}
}

// An earlier run's backup is never used: a run killed after its backup (no cleanup ran) leaves
// it in current/, and the next run that finds the original sets it aside and takes a new one.
func TestOnlyThisRunsSnapshotAuthorizesRemoval(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-export", "")
	r.migrate() // backed up the state, then failed and set the attempt aside
	r.remove("fail-export")
	aborted, _ := filepath.Glob(filepath.Join(r.agent.State, "ada", "aborted", "*"))
	// As if killed: the attempt, with its backup receipt, is still current.
	os.Rename(aborted[0], r.migration(""))
	os.WriteFile(r.migration("backup.json"), []byte(`{"schema":"quiesced-backup-v4","old_id":"old","sha256":"x","workspace_sha256":"y","hermes_commit":"0123456789abcdef0123456789abcdef01234567"}`), 0o600)
	r.remove("calls")
	if err := r.migrate(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	r.order("job backup make", "msb workspace export", "msb remove")
	if again, _ := filepath.Glob(filepath.Join(r.agent.State, "ada", "aborted", "*")); len(again) != 1 {
		t.Fatalf("the stale attempt was not set aside: %v", again)
	}
}

// A failure after the restore resumes: the new VM is not checked as empty again (it no longer
// is), and the restore steps run again over what they wrote.
func TestFailureAfterRestoreResumes(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-slack-move", "")
	if err := r.migrate(); err == nil {
		t.Fatal("passed")
	}
	if strings.Contains(r.calls(), "guest systemctl enable") {
		t.Fatalf("started the gateway before Slack was set up:\n%s", r.calls())
	}
	r.remove("fail-slack-move")
	r.remove("calls")
	if err := r.migrate(); err != nil {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	for _, step := range []string{"job drain", "msb remove", "msb create", "job fresh"} {
		if strings.Contains(r.calls(), step) {
			t.Fatalf("the resumed run repeated %s:\n%s", step, r.calls())
		}
	}
	r.order("job restore", "job slack move", "guest systemctl enable --now hermes-gateway.service")
}

func TestActivationRetryStartsWithoutRestoring(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-selftest", "")
	if err := r.migrate(); err == nil {
		t.Fatal("passed")
	}
	r.remove("calls")
	r.remove("fail-selftest")
	if err := r.migrate(); err != nil {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	if strings.Contains(r.calls(), "job restore") || strings.Contains(r.calls(), "job align") {
		t.Fatalf("restored again after activation:\n%s", r.calls())
	}
	r.order("systemctl enable hermes-vm@ada.service", "guest systemctl enable --now hermes-gateway.service", "job ready", "job selftest")
}

// A move that stopped on a bad key is finished by rotating it: secret set restarts the new VM,
// which holds the agent's state by then, and the next run only checks again.
func TestAMoveThatStoppedOnAKeyGoesOnWithANewOne(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-selftest", "")
	if err := r.migrate(); err == nil {
		t.Fatal("passed")
	}
	r.remove("calls")
	r.write("secrets-ada", "MODEL_API_KEY api.example.com\n")
	if err := r.agent.Rekey(r.ctx, modelKey); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	r.order("job drain engage", "systemctl stop hermes-vm@ada.service", "systemctl start hermes-vm@ada.service", "job ready")
	r.remove("calls")
	r.remove("fail-selftest")
	if err := r.migrate(); err != nil {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	if strings.Contains(r.calls(), "job restore") || strings.Contains(r.calls(), "msb create") || r.completedMigrations() == nil {
		t.Fatalf("calls:\n%s", r.calls())
	}
}

// Before the new VM's first start the key is only stored, and that VM stopped so that it reads
// it: the gateway never starts in a VM that is half restored.
func TestAKeyRotatedBeforeTheFirstStartWaitsForTheNextRun(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-slack-move", "")
	if err := r.migrate(); err == nil {
		t.Fatal("passed")
	}
	r.remove("calls")
	r.write("secrets-ada", "MODEL_API_KEY api.example.com\n")
	if err := r.agent.Rekey(r.ctx, modelKey); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if !r.has("systemctl stop hermes-vm@ada.service") || strings.Contains(r.calls(), "systemctl start") || strings.Contains(r.calls(), "job ") ||
		!strings.Contains(r.out.String(), "run it again, and it goes on with this key") {
		t.Fatalf("calls:\n%s\n%s", r.calls(), r.out.String())
	}
	r.remove("calls")
	r.remove("fail-slack-move")
	if err := r.migrate(); err != nil {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	r.order("systemctl start hermes-vm@ada.service", "job restore", "guest systemctl enable --now hermes-gateway.service", "job selftest")
}

// A gateway that never came up after the new VM's activation is started by the next run, not by
// the key: no command waits for one nothing starts.
func TestAKeyRotatedAfterAFailedFirstStartWaitsForTheNextRun(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-gateway-start", "")
	if err := r.migrate(); failureClass(err) != "gateway_start_failed" {
		t.Fatalf("err %v", err)
	}
	r.remove("fail-gateway-start")
	r.remove("calls")
	r.write("secrets-ada", "MODEL_API_KEY api.example.com\n")
	if err := r.agent.Rekey(r.ctx, modelKey); err != nil || strings.Contains(r.calls(), "job ready") {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if err := r.migrate(); err != nil {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	r.order("systemctl stop hermes-vm@ada.service", "systemctl start hermes-vm@ada.service", "guest systemctl enable --now hermes-gateway.service", "job selftest")
}

// A reset that failed before it replaced the VM leaves the old agent at work: a rotated key
// reaches it by a restart, whatever becomes of the reset.
func TestAKeyRotatedAfterAFailedResetReachesTheOldAgent(t *testing.T) {
	for name, plant := range map[string]string{"the drain failed": "fail-drain", "the removal failed": "fail-remove"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.write(plant, "1")
			if err := r.run(); err == nil {
				t.Fatal("passed")
			}
			r.remove(plant)
			r.remove("calls")
			r.write("secrets-ada", "MODEL_API_KEY api.example.com\n")
			if err := r.agent.Rekey(r.ctx, modelKey); err != nil {
				t.Fatalf("%v\n%s", err, r.calls())
			}
			r.order("job drain engage", "systemctl stop hermes-vm@ada.service", "systemctl start hermes-vm@ada.service", "job ready")
			if !strings.Contains(r.out.String(), "The VM uses the stored key from this start on") {
				t.Fatalf("output:\n%s", r.out.String())
			}
		})
	}
}

// A move that fails its check never finishes: the transaction stays open for a rerun.
func TestAFailedCheckNeverFinishes(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-selftest", "")
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "planted_failure") {
		t.Fatalf("err %v", err)
	}
	if r.completedMigrations() != nil {
		t.Fatal("finished without a passing check")
	}
}

func TestChangedArchiveIsRefused(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-slack-move", "")
	r.migrate()
	os.WriteFile(r.migration("workspace.tar.zst"), []byte("changed"), 0o600)
	r.remove("fail-slack-move")
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "archive_digest_changed") {
		t.Fatalf("err %v", err)
	}
}

func TestAMissingVMNeedsThisBackupsRemovalReceipt(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-export", "")
	r.migrate()
	r.remove("fail-export")
	r.vms()
	r.remove("calls")
	if err := r.migrate(); err == nil {
		t.Fatal("created a VM without a backup")
	}
	if strings.Contains(r.calls(), "msb create") {
		t.Fatalf("created:\n%s", r.calls())
	}
}

func TestAnOpenRecreateBlocksAMigrate(t *testing.T) {
	r := newMigrateRig(t)
	os.MkdirAll(filepath.Join(r.agent.State, "ada", "reseed", "current"), 0o700)
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "recreate_transaction_pending") {
		t.Fatalf("err %v", err)
	}
}

// Nothing the agent's VM prepares can reach the host as a file system object: archives cross
// only as bytes, never through a copy tool that recreates links, hardlinks or folders.
func TestArchivesCrossOnlyAsBytes(t *testing.T) {
	r := newMigrateRig(t)
	if err := r.migrate(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if strings.Contains(r.calls(), "msb cp") || strings.Contains(r.calls(), "msb copy") {
		t.Fatalf("a copy tool wrote on the host:\n%s", r.calls())
	}
	done := r.completedMigrations()
	info, err := os.Lstat(filepath.Join(r.agent.State, "ada", "completed", done[0], "state.zip"))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("state.zip %v %v", info, err)
	}
}

// shrinkingFree reports room for a whole archive pair on the first reading (the check before
// downtime), then only after bytes above the reserve.
func shrinkingFree(after int64) func(string) (int64, error) {
	first := true
	return func(string) (int64, error) {
		if first {
			first = false
			return reserve + 2*(20<<30), nil
		}
		return after, nil
	}
}

// Failed attempts are set aside without their archives: retries cannot pile the VM's data up.
func TestASetAsideAttemptKeepsNoArchives(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-export", "")
	r.migrate()
	kept, _ := filepath.Glob(filepath.Join(r.agent.State, "ada", "aborted", "*", "*"))
	for _, path := range kept {
		if strings.Contains(path, "state.zip") || strings.Contains(path, "workspace.tar.zst") {
			t.Fatalf("kept %s", path)
		}
	}
	if len(kept) == 0 {
		t.Fatal("kept no receipts either")
	}
}

// The VM decides how much it sends: every stream stops at the room left above the reserve, and
// a migrate without room refuses before any downtime.
func TestStreamsFromTheVMAreBounded(t *testing.T) {
	r := newMigrateRig(t)
	r.agent.Free = func(string) (int64, error) { return reserve, nil }
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "not_enough_free_space") {
		t.Fatalf("no room: %v", err)
	}
	if strings.Contains(r.calls(), "job drain") {
		t.Fatalf("drained without room:\n%s", r.calls())
	}

	// Room for the pair at first, then almost none: each stream still stops at what is left.
	r = newMigrateRig(t)
	r.agent.Free = shrinkingFree(reserve + 50)
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "backup_larger_than_allowed") {
		t.Fatalf("oversized backup: %v", err)
	}
	if strings.Contains(r.calls(), "msb remove") {
		t.Fatalf("removed after an oversized backup:\n%s", r.calls())
	}

	r = newMigrateRig(t)
	r.agent.Free = shrinkingFree(reserve + 10000)
	r.write("bigws", "")
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "workspace_larger_than_allowed") {
		t.Fatalf("flooding workspace: %v", err)
	}
	if strings.Contains(r.calls(), "msb remove") {
		t.Fatalf("removed after a flooding workspace:\n%s", r.calls())
	}
	if partial, _ := filepath.Glob(filepath.Join(r.agent.State, "ada", "aborted", "*", "*.partial")); len(partial) != 0 {
		t.Fatalf("kept partial streams: %v", partial)
	}
}

// State outside the workspace in _external/ (persistence surviving a reset) is refused by the
// VM's own check, and the migrate stops before the old VM is removed.
func TestExternalStateOutsideTheWorkspaceIsRefusedBeforeRemoval(t *testing.T) {
	r := newMigrateRig(t)
	r.write("external", "")
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "archive_external_path_not_allowed") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "msb remove") {
		t.Fatalf("removed:\n%s", r.calls())
	}
}

// The bytes the host stored must be exactly the ones the VM hashed: a stream cut short or
// changed on the way never authorizes a removal.
func TestAnArchiveChangedInTransitIsRefused(t *testing.T) {
	r := newMigrateRig(t)
	r.write("tamper", "")
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "archive_changed_in_transit") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "msb remove") {
		t.Fatalf("removed:\n%s", r.calls())
	}
}

// The host never parses an archive from a VM: every parser is attack surface (a crafted zip
// index once made Go's reader load millions of entries), and one that read names differently
// from the restore's could be fooled. Content checks run in the VMs, with the restore's parser.
func TestTheHostNeverParsesVMArchives(t *testing.T) {
	// Every host package that handles data from a VM; internal/guest writes its own job files
	// into a tar for the VM and never reads one back.
	var files []string
	for _, dir := range []string{".", "../cli", "../msb", "../secret", "../guard", "../registry", "../config",
		"../progress", "../..", "../../cmd/troupe"} {
		found, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		files = append(files, found...)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, _ := os.ReadFile(file)
		for _, parser := range []string{`"archive/zip"`, `"archive/tar"`, `"compress/`} {
			if strings.Contains(string(data), parser) {
				t.Errorf("%s imports %s", file, parser)
			}
		}
	}
}

// After removal was authorized, a failure that still finds the old VM listed (msb remove cut off
// mid-way) keeps the attempt's archives: they may be the agent's only copy.
func TestArchivesAreKeptOnceRemovalWasAuthorized(t *testing.T) {
	r := newMigrateRig(t)
	// The removal "fails" with the old VM still listed, after the authorization.
	r.write("fail-remove", "")
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "removal_failed") {
		t.Fatalf("err %v", err)
	}
	// Left in place for the next run, never moved aside or restarted here.
	if _, err := os.Stat(r.migration("state.zip")); err != nil {
		t.Fatalf("the archives of an authorized removal were not left in place: %v", err)
	}
	if strings.Contains(r.calls(), "systemctl start hermes-vm@") || strings.Contains(r.calls(), "guest systemctl enable") {
		t.Fatalf("restarted a VM whose removal was under way:\n%s", r.calls())
	}
}

// A failure before the removal is authorized never starts a gateway that was stopped before
// the migrate: the recovery restores only what the run itself stopped.
func TestMigrateFailureLeavesAStoppedAgentStopped(t *testing.T) {
	r := newMigrateRig(t)
	r.stopped()
	r.write("fail-backup-make", "")
	if err := r.migrate(); err == nil {
		t.Fatal("passed")
	}
	// The backup is taken in the VM, so its unit booted it; no exec did.
	if !strings.Contains(r.calls(), "guest systemctl stop hermes-gateway.service") || strings.Contains(r.calls(), "BOOTED") {
		t.Fatalf("failed before the gateway stop, so the recovery was never exercised:\n%s", r.calls())
	}
	// Only the restart depends on the agent having been up: the attempt is still set aside, so a
	// later run starts clean.
	if aborted, _ := os.ReadDir(filepath.Join(r.agent.State, "ada", "aborted")); len(aborted) != 1 {
		t.Fatalf("aborted %v", aborted)
	}
	if _, err := os.Stat(r.migration("")); err == nil {
		t.Fatal("the failed attempt stayed current")
	}
	// The VM the run booted is stopped again, through its unit, and no gateway is started.
	r.order("systemctl start hermes-vm@ada.service", "job backup make", "systemctl stop hermes-vm@ada.service")
	if !strings.Contains(r.read("vms"), "ada old Stopped") || strings.TrimSpace(r.read("unit-hermes-vm@ada.service")) != "inactive" ||
		strings.Contains(r.calls(), "guest systemctl enable") {
		t.Fatalf("the stopped agent was left running:\n%s", r.calls())
	}
	if !strings.Contains(r.out.String(), "the agent was stopped before and is stopped again") {
		t.Fatalf("output:\n%s", r.out.String())
	}
}

// An image that does not build stops a migrate before its backup or any removal.
func TestMigrateStopsOnAFailingImageBuild(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-build", "")
	if err := r.migrate(); failureClass(err) != "vm_image_build_failed" {
		t.Fatalf("err %v\n%s", err, r.calls())
	}
	for _, step := range []string{"job", "guest", "systemctl stop hermes-vm@", "msb remove", "msb create"} {
		if strings.Contains(r.calls(), step) {
			t.Fatalf("%s ran after a failed build:\n%s", step, r.calls())
		}
	}
}

// A migrate without the docker CLI is refused before anything changes.
func TestMigrateNeedsTheDockerCLI(t *testing.T) {
	r := newMigrateRig(t)
	r.withoutDocker()
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "docker_cli_missing") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "systemctl stop") || strings.Contains(r.calls(), "job") {
		t.Fatalf("acted:\n%s", r.calls())
	}
}

// A VM that is missing has nothing to move: its first VM comes from troupe create.
func TestMigrateNeedsTheVM(t *testing.T) {
	r := newMigrateRig(t)
	r.vms()
	if err := r.migrate(); failureClass(err) != "vm_missing; troupe create makes an agent's first VM" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "docker") || strings.Contains(r.calls(), "msb create") {
		t.Fatalf("acted:\n%s", r.calls())
	}
}

// A gateway that still has a process after its stop, or that Hermes itself still counts as
// running, never lets the backup start.
func TestABackupNeedsTheGatewayProvenStopped(t *testing.T) {
	for plant, want := range map[string]string{"gateway-survives": "gateway_stop_failed", "fail-gateway-stopped": "gateway_not_stopped",
		"fail-gateway-stop": "gateway_stop_failed"} {
		t.Run(plant, func(t *testing.T) {
			r := newMigrateRig(t)
			r.write(plant, "")
			if err := r.migrate(); failureClass(err) != want {
				t.Fatalf("err %v\n%s", err, r.calls())
			}
			if strings.Contains(r.calls(), "backup make") || strings.Contains(r.calls(), "msb remove") {
				t.Fatalf("backed up or removed:\n%s", r.calls())
			}
		})
	}
}

// The agent's config must still enable Slack alone before the move: the new VM's Slack setup
// would refuse it after the removal.
func TestMigrateRefusesAnAgentWithAnotherChannelBeforeAnyDowntime(t *testing.T) {
	r := newMigrateRig(t)
	r.write("fail-slack-channel", "")
	if err := r.migrate(); failureClass(err) != "slack_not_the_only_channel" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "job drain engage") || strings.Contains(r.calls(), "guest systemctl stop") {
		t.Fatalf("drained or stopped:\n%s", r.calls())
	}
}

// The room a resize needs is what the VM's root filesystem holds, not its declared size: a large
// disk with little on it can still move. The VM's answer only lowers the bar within the declared
// disk; a missing or absurd one counts the declared disk.
func TestRoomForAPairCountsWhatTheRootHolds(t *testing.T) {
	declared := 100
	for name, c := range map[string]struct {
		answer string // the disk job's answer; "" is the fake's default, with no used_bytes
		ok     bool
	}{
		"10 GiB held":          {`{"step": "disk", "status": "passed", "used_bytes": 10737418240}`, true},
		"20 GiB held":          {`{"step": "disk", "status": "passed", "used_bytes": 21474836480}`, false},
		"no answer":            {"", false},
		"more than declared":   {`{"step": "disk", "status": "passed", "used_bytes": 1099511627776}`, false},
		"a failed job":         {`{"step": "disk", "status": "failed"}`, false},
		"a negative used size": {`{"step": "disk", "status": "passed", "used_bytes": -1}`, false},
		"past int64":           {`{"step": "disk", "status": "passed", "used_bytes": 1e30}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newMigrateRig(t)
			r.opts.Kit.RootGiB = declared
			// Room for two 11 GiB archives above the reserve, never for two declared disks.
			r.agent.Free = func(string) (int64, error) { return reserve + 30<<30, nil }
			if c.answer != "" {
				r.write("answer-disk", c.answer+"\n")
			}
			err := r.migrate()
			refused := err != nil && strings.Contains(err.Error(), "not_enough_free_space")
			if refused == c.ok {
				t.Fatalf("err %v\n%s", err, r.calls())
			}
			if refused && strings.Contains(r.calls(), "job drain") {
				t.Fatalf("drained without room:\n%s", r.calls())
			}
		})
	}
}

// A stopped agent's VM is never asked how much it holds: the exec would boot it, and a refusal for
// space would leave it running. Its declared disk is counted instead.
func TestRoomForAPairNeverBootsAStoppedVM(t *testing.T) {
	r := newMigrateRig(t)
	r.stopped()
	r.opts.Kit.RootGiB = 100
	r.agent.Free = func(string) (int64, error) { return reserve + 30<<30, nil }
	r.write("answer-disk", `{"step": "disk", "status": "passed", "used_bytes": 1024}`+"\n")
	if err := r.migrate(); err == nil || !strings.Contains(err.Error(), "not_enough_free_space") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "job disk") || strings.Contains(r.calls(), "BOOTED") || strings.Contains(r.calls(), "systemctl start hermes-vm@") {
		t.Fatalf("asked a stopped VM:\n%s", r.calls())
	}
}

// Once a move has authorized the old VM's removal, the backup is the agent's last state: an
// interrupted removal resumes with it, and nothing starts the old VM in between.
func TestAnInterruptedRemovalOfAMoveResumesWithItsBackup(t *testing.T) {
	for name, stop := range map[string]func(r *rig){
		"msb could not remove it": func(r *rig) { r.write("fail-remove", "") },
		"a Ctrl+C in the wait":    func(r *rig) { r.interruptAt("msb remove") },
	} {
		t.Run(name, func(t *testing.T) {
			r := newMigrateRig(t)
			stop(r)
			if err := r.migrate(); err == nil {
				t.Fatal("passed")
			}
			r.uninterrupted()
			if strings.TrimSpace(r.read("unit-hermes-vm@ada.service")) != "inactive" || strings.Contains(r.calls(), "systemctl enable --now hermes-vm@") {
				t.Fatalf("the old VM was started after its removal was authorized:\n%s", r.calls())
			}
			if strings.Contains(r.read("vms"), "ada") {
				if err := r.agent.Start(r.ctx); !strings.Contains(failureClass(err), "move_open") {
					t.Fatalf("troupe start during an open move: %v", err)
				}
			}
			r.remove("fail-remove")
			r.remove("calls")
			if err := r.migrate(); err != nil {
				t.Fatalf("resume: %v\n%s", err, r.calls())
			}
			if strings.Contains(r.calls(), "job backup make") || !strings.Contains(r.read("vms"), "ada new-1 Running") || r.read("restored-workspace") != "TARDATA\n" {
				t.Fatalf("calls:\n%s", r.calls())
			}
		})
	}
}

// A Ctrl+C before the removal is authorized puts the agent back as it was, its unit enabled.
func TestAMoveInterruptedBeforeTheAuthorizationRunsTheAgentAgain(t *testing.T) {
	r := newMigrateRig(t)
	r.interruptAt("systemctl disable --now hermes-vm@")
	if err := r.migrate(); err != ErrInterrupted {
		t.Fatalf("err %v", err)
	}
	r.order("systemctl disable --now hermes-vm@ada.service", "systemctl enable hermes-vm@ada.service", "guest systemctl enable --now hermes-gateway.service")
	if !strings.Contains(r.read("vms"), "ada old Running") || strings.Contains(r.calls(), "msb remove") {
		t.Fatalf("calls:\n%s", r.calls())
	}
}

// A rebuild is the same move, under its own name.
func TestARebuildIsAMoveUnderItsOwnName(t *testing.T) {
	r := newMigrateRig(t)
	r.agent.Command = "rebuild"
	if err := r.migrate(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if out := r.out.String(); !strings.Contains(out, "Ada rebuild: ok") || strings.Contains(out, "upgrade") {
		t.Fatalf("output:\n%s", out)
	}
}

// A kit's own part of a move runs on the restored state and before the gateway; when it fails,
// the gateway never starts and the next run goes on from there.
func TestAKitsPartOfAMoveRunsBeforeTheGateway(t *testing.T) {
	r := newMigrateRig(t)
	kit, _ := filepath.Rel(r.dir, registry.KitFolder(r.data, testRef))
	r.write(kit+"/tools/moved.py", "# kit move\n")
	r.opts.Kit = r.readKit()
	r.write("fail-kit-moved.py-run", "")
	if err := r.migrate(); failureClass(err) != "moved_run_failed: planted_failure" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "guest systemctl enable") {
		t.Fatalf("the gateway started:\n%s", r.calls())
	}
	r.remove("fail-kit-moved.py-run")
	if err := r.migrate(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	r.order("msb workspace restore", "job kit moved.py run", "msb workspace restore", "job kit moved.py run",
		"guest systemctl enable --now hermes-gateway.service")
}

// moveFolder runs a move's shell script with folder as the agent's home.
func moveFolder(t *testing.T, script, folder string, in []byte) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", strings.ReplaceAll(script, "/home/agent", folder))
	cmd.Stdin = bytes.NewReader(in)
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%w: %s", err, errs.String())
	}
	return out, err
}

// The archive carries the workspace and the files of the profiles' containers whole, the folders
// and links Hermes's backup leaves out included, and only those two places are written.
func TestTheWorkspaceArchiveCarriesTheContainersFiles(t *testing.T) {
	for _, tool := range []string{"zstd", "mountpoint"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not here")
		}
	}
	old, fresh := t.TempDir(), t.TempDir()
	write := func(root, name, text string) {
		os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755)
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(fresh, name))
		return string(data)
	}
	box := ".hermes/profiles/ana/sandboxes/docker/default/"
	write(old, "workspace/.git/HEAD", "kept")
	write(old, box+"home/backups/a", "kept")
	write(old, box+"workspace/.git/HEAD", "kept")
	os.Symlink("a", filepath.Join(old, box, "home/backups/link"))
	// Folders nobody can write to, as Go's module cache has.
	for _, name := range []string{"workspace/mod/go.mod", box + "home/go/mod/go.mod"} {
		write(old, name, "kept")
		os.Chmod(filepath.Dir(filepath.Join(old, name)), 0o555)
	}
	t.Cleanup(func() {
		for _, root := range []string{old, fresh} {
			exec.Command("chmod", "-R", "u+rwX", root).Run()
		}
	})
	write(old, ".hermes/profiles/ana/config.yaml", "old")
	write(fresh, "workspace/seeded", "gone")
	write(fresh, ".hermes/profiles/ana/config.yaml", "restored")
	write(fresh, box+"home/partial", "gone")
	write(fresh, ".moved.killed/workspace/a", "gone")
	data, err := moveFolder(t, workspaceExport, old, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The second time over its own result, as a resumed move does.
	for range 2 {
		if _, err := moveFolder(t, workspaceRestore, fresh, data); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(filepath.Join(fresh, "workspace/mod")); err != nil || info.Mode().Perm() != 0o555 {
		t.Errorf("mode not kept: %v %v", info, err)
	}
	for name, want := range map[string]string{"workspace/mod/go.mod": "kept", box + "home/go/mod/go.mod": "kept",
		"workspace/.git/HEAD": "kept", box + "home/backups/link": "kept", box + "workspace/.git/HEAD": "kept",
		".hermes/profiles/ana/config.yaml": "restored", "workspace/seeded": "", box + "home/partial": ""} {
		if got := read(name); got != want {
			t.Errorf("%s: %q, not %q", name, got, want)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(fresh, ".moved.*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	// An archive that names another place, as a compromised agent's could, writes nothing there.
	write(old, ".bashrc", "planted")
	planted, err := exec.Command("tar", "--zstd", "-cf", "-", "-C", old, "workspace", ".bashrc").Output()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := moveFolder(t, workspaceRestore, fresh, planted); err != nil || read(".bashrc") != "" {
		t.Errorf("wrote outside: %v", err)
	}
	// An agent with no profiles moves its workspace alone.
	exec.Command("chmod", "-R", "u+rwX", old).Run()
	os.RemoveAll(filepath.Join(old, ".hermes"))
	if data, err = moveFolder(t, workspaceExport, old, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := moveFolder(t, workspaceRestore, t.TempDir(), data); err != nil {
		t.Fatal(err)
	}
}
