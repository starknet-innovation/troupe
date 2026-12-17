package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/starknet-innovation/troupe/internal/guard"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/secret"
)

// rig is a machine with ada as troupe keeps her: her record and seeds in troupe's data folder,
// on a kept kit with Slack and both kit tools, and her three keys stored.
type rig struct {
	*machine
	data     string
	reg      registry.Registry
	agent    *Agent
	opts     RecreateOptions
	out, err bytes.Buffer
}

// testRef is the pinned kit the rig's ada runs; testHermes, the Hermes version its record names.
const (
	testRef    = "ghcr.io/example/coder:1.2.0"
	testHermes = "0.9.7"
)

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{machine: newMachine(t)}
	r.write("unit-collector.timer", "active\n")
	r.write("secrets-ada", "MODEL_API_KEY api.example.com\nSLACK_BOT_TOKEN slack.com,files.slack.com\nSLACK_APP_TOKEN slack.com\n")
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	r.agent = &Agent{
		Name: "ada", Command: "reset", Paths: guard.Paths{Pairs: r.path("pairs")}, Slack: true,
		Terminal: strings.NewReader(""), State: r.path("state"),
		Printer: &progress.Printer{Agent: "Ada", Out: &r.out, Err: &r.err, Now: func() time.Time { return clock }},
		Runner:  r.runner(),
		Timing:  testTiming(),
	}
	r.kit()
	r.reg = registry.Registry{Data: r.data, Boundary: [2]string{"C0BBBBBBBB", "C0CCCCCCCC"}}
	services, err := r.reg.Services("ada")
	if err != nil {
		t.Fatal(err)
	}
	store := &secret.Store{Agent: "ada", Services: services, Root: r.path("credentials")}
	r.ciphertexts(store)
	r.opts = RecreateOptions{Kit: r.readKit(), Secrets: store, Units: func() error { return nil }, CollectorTimer: "collector.timer"}
	return r
}

// kit writes troupe's data folder: the kept kit (its record, services, Slack manifest, tools and
// seeds) and ada's folder (her record, seeds and Slack workspace).
func (r *rig) kit() {
	r.t.Helper()
	r.data = r.path("data")
	kit, _ := filepath.Rel(r.dir, registry.KitFolder(r.data, testRef))
	r.write(kit+"/"+registry.PublishedFile, `{"reference":"`+testRef+`","type":"coder","version":"1.2.0","hermes":"`+testHermes+`","format":2}`)
	r.write(kit+"/services.json", `{"services":[
 {"name":"model","prompt":"Model API key","required":true,"env":"MODEL_API_KEY","hosts":["api.example.com"]},
 {"name":"slack-bot","prompt":"Slack bot token","required":true,"slack":true,"env":"SLACK_BOT_TOKEN","hosts":["slack.com","files.slack.com"]},
 {"name":"slack-app","prompt":"Slack app token","required":true,"slack":true,"env":"SLACK_APP_TOKEN","hosts":["slack.com"]}]}`)
	r.write(kit+"/slack-app-manifest.json", `{"oauth_config":{"scopes":{"bot":["chat:write","im:history"]}}}`)
	r.write(kit+"/tools/seed-check.py", "# kit seed rules\n")
	r.write(kit+"/tools/setup.py", "# kit setup\n")
	r.write(kit+"/files/home/.hermes/config.yaml", "model: x\n")
	r.write("data/agents/ada/files/home/.hermes/.env", "SLACK_MANAGER=U0EEEEEEEE\nSLACK_HOME_CHANNEL=C0DDDDDDDD\nSLACK_ALLOWED_USERS=U0EEEEEEEE\n")
	r.write("data/agents/ada/files/home/.hermes/SOUL.md", "I am Ada.\n")
	r.write("data/agents/ada/slack.env", "SLACK_WORKSPACE=T0AAAAAAAA\n")
	r.record(registry.Record{Reference: testRef, Type: "coder", Version: "1.2.0", CreatedAt: "2026-01-02T03:04:05Z", DisplayName: "Ada",
		CPUs: 2, MemoryGiB: 4, RootGiB: 20, DockerGiB: 5, Services: []string{"model", "slack-bot", "slack-app"}})
}

func (r *rig) record(rec registry.Record) {
	r.t.Helper()
	if err := registry.WriteRecord(filepath.Join(r.data, "agents", "ada"), rec); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) readKit() *Kit {
	r.t.Helper()
	kit, err := ReadKit(r.reg, "ada")
	if err != nil {
		r.t.Fatal(err)
	}
	return kit
}

// withoutSlack makes ada an agent whose kit has no Slack and no tools, with one key.
func (r *rig) withoutSlack() {
	r.t.Helper()
	kit := registry.KitFolder(r.data, testRef)
	os.RemoveAll(filepath.Join(kit, "tools"))
	os.Remove(filepath.Join(r.data, "agents/ada/slack.env"))
	r.write("data/agents/ada/files/home/.hermes/.env", "# written by troupe\n")
	rec, err := r.reg.Record("ada")
	if err != nil {
		r.t.Fatal(err)
	}
	rec.Services = []string{"model"}
	r.record(rec)
	r.agent.Slack = false
	r.opts.Kit = r.readKit()
	r.opts.Secrets.Services, _ = r.reg.Services("ada")
}

func (r *rig) ciphertexts(store *secret.Store) {
	header, _ := hex.DecodeString("ef4ac13679a9480ea7db68897f9f165d")
	data := base64.StdEncoding.EncodeToString(append(header, bytes.Repeat([]byte{7}, 120)...))
	os.MkdirAll(filepath.Join(store.Root, "ada"), 0o700)
	os.Chmod(store.Root, 0o700)
	for _, svc := range store.Services {
		os.WriteFile(store.File(svc), []byte(data), 0o600)
	}
}

func (r *rig) run() error {
	return r.agent.Recreate(r.ctx, r.opts)
}

func (r *rig) current(name string) string {
	return filepath.Join(r.agent.State, "ada", "reseed", "current", name)
}

func (r *rig) completed() []string {
	entries, _ := os.ReadDir(filepath.Join(r.agent.State, "ada", "reseed", "completed"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// stuck makes the VM survive its unit's stop and msb's: a run then fails before any removal.
func (r *rig) stuck() {
	r.write("survives-stops", "2")
	r.agent.Timing.StopWait = time.Millisecond
}

func TestRecreateRunsEveryStepInOrder(t *testing.T) {
	r := newRig(t)
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s%s\ncalls:\n%s", err, r.out.String(), r.err.String(), r.calls())
	}
	r.order("systemctl stop collector.timer", "docker build cacheonly", "job kit seed-check.py validate", "job drain",
		"systemctl stop hermes-vm@ada.service", "msb stop --timeout 100 ada", "msb remove --force ada",
		"docker build load troupe.local/ada:vm", "docker save troupe.local/ada:vm", "msb load", "docker image rm troupe.local/ada:vm",
		"msb create troupe.local/ada:vm", "systemctl start hermes-vm@ada.service", "job issuer ghcr.io",
		"job fresh", "job kit seed-check.py check", "job slack setup", "job kit setup.py run",
		"systemctl enable hermes-vm@ada.service", "guest systemctl enable --now hermes-gateway.service",
		"job ready --platform slack", "systemctl start collector.timer")
	// The kit's seed rules run in the old VM while it still runs, the image is built from the
	// pinned kit with the agent's own files as its second context.
	if strings.Index(r.calls(), "job kit seed-check.py validate") > strings.Index(r.calls(), "systemctl stop hermes-vm@") {
		t.Fatal("the kit's seed rules ran after the VM was stopped")
	}
	if got, want := r.read("build"), "FROM "+testRef+" files="+filepath.Join(r.data, "agents/ada/files")+"\n"; got != want {
		t.Fatalf("build %q, want %q", got, want)
	}
	if !strings.Contains(r.out.String(), "Ada creation: Building Ada's VM image from its kit and creating the VM.") {
		t.Fatalf("output:\n%s", r.out.String())
	}
	done := r.completed()
	if len(done) != 1 {
		t.Fatalf("completed %v", done)
	}
	if _, err := os.Stat(r.current("")); err == nil {
		t.Fatal("the transaction folder was left open")
	}
	// The receipt keeps the composed seeds' bytes, what later updates measure edits against.
	checkInstalled(t, filepath.Join(r.agent.State, "ada", "reseed", "completed"), done[0])
	if info, err := os.Stat(filepath.Join(r.agent.State, "ada", "reseed", "completed", done[0], "seeds", "SOUL.md")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("kept seed file: %v %v", info, err)
	}
	if !strings.Contains(r.out.String(), "Ada reset: ok") {
		t.Fatalf("output:\n%s", r.out.String())
	}
	if strings.Contains(r.calls(), "BOOTED") {
		t.Fatalf("an exec booted a stopped VM:\n%s", r.calls())
	}
}

// The keys reach msb create in its environment only, with its temporary files in memory: never
// as arguments, in the log or in the output.
func TestTheKeysReachTheCreationInItsEnvironmentOnly(t *testing.T) {
	r := newRig(t)
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if !r.has("created with keys: MODEL_API_KEY SLACK_BOT_TOKEN SLACK_APP_TOKEN tmp=/dev/shm") {
		t.Fatalf("calls:\n%s", r.calls())
	}
	logs, _ := filepath.Glob(filepath.Join(r.agent.State, "ada", "reseed", "completed", "*", "native.log"))
	if len(logs) != 1 {
		t.Fatalf("logs %v", logs)
	}
	log, _ := os.ReadFile(logs[0])
	if !bytes.Contains(log, []byte("create")) {
		t.Fatalf("the log does not show the creation:\n%s", log)
	}
	for where, text := range map[string]string{"calls": r.calls(), "log": string(log), "output": r.out.String() + r.err.String()} {
		if strings.Contains(text, plantedKey) {
			t.Fatalf("a key is in the %s", where)
		}
	}
}

// The image archive is as large as the kit and holds the agent's seeds: no folder ever lists it,
// so nothing of it outlives the run, and Docker's copy of the image is removed. A reset --check
// running beside another run finds nothing of that run's to delete.
func TestTheImageArchiveIsNeverListedAndDockerKeepsNoImage(t *testing.T) {
	for _, fail := range []string{"", "fail-save", "fail-load"} {
		r := newRig(t)
		scratch := filepath.Dir(msb.Home())
		other := filepath.Join(os.Getenv("HOME"), ".local/state/troupe/ada/vm-image-of-another-run")
		os.MkdirAll(other, 0o700)
		if fail != "" {
			r.write(fail, "")
		}
		// The fake docker lists the scratch folder while it writes the archive.
		r.write("scratch", scratch)
		if err := r.run(); (err == nil) != (fail == "") {
			t.Fatalf("%s: err %v", fail, err)
		}
		if fail == "" && r.read("loaded") != "image\n" {
			t.Fatalf("msb loaded %q, not the saved archive", r.read("loaded"))
		}
		if listed := r.read("listed"); strings.Contains(listed, "scratch-") {
			t.Fatalf("the archive is listed while it is written:\n%s", listed)
		}
		if !r.has("docker image rm troupe.local/ada:vm") {
			t.Fatalf("%s: Docker kept the image:\n%s", fail, r.calls())
		}
		if _, err := os.Stat(other); err != nil {
			t.Fatal("deleted a folder that is not this run's")
		}
	}
}

func TestFailureBeforeRemovalStartsTheOldVMAgain(t *testing.T) {
	r := newRig(t)
	r.stuck()
	err := r.run()
	if failureClass(err) != "vm_still_running" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "msb remove") || strings.Contains(r.calls(), "msb create") {
		t.Fatalf("removed or created after a failed stop:\n%s", r.calls())
	}
	r.order("systemctl stop hermes-vm@ada.service", "systemctl start hermes-vm@ada.service", "systemctl start collector.timer")
	if !strings.Contains(r.out.String(), "Nothing was removed") {
		t.Fatalf("output:\n%s", r.out.String())
	}
}

func TestFailureAfterRemovalNeverRestoresAndResumes(t *testing.T) {
	r := newRig(t)
	r.write("fail-create", "")
	if err := r.run(); failureClass(err) != "vm_create_failed" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "systemctl start hermes-vm@") {
		t.Fatalf("started a unit after removal:\n%s", r.calls())
	}
	if _, err := os.Stat(r.current("removed.json")); err != nil {
		t.Fatal("the removal receipt is missing")
	}
	// Fixed and run again: no second drain or removal, the creation resumes and finishes.
	r.remove("fail-create")
	r.remove("calls")
	if err := r.run(); err != nil {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	if strings.Contains(r.calls(), "job drain") || strings.Contains(r.calls(), "msb remove") {
		t.Fatalf("the resumed run drained or removed again:\n%s", r.calls())
	}
	r.order("created with keys", "job fresh", "guest systemctl enable --now hermes-gateway.service")
}

// A VM whose creation did not reach its first start is not kept: the resumed run removes it
// and builds it again, so the fresh checks see a VM nothing has run in.
func TestResumeBeforeTheFirstStartBuildsTheVMAgain(t *testing.T) {
	r := newRig(t)
	r.write("fail-slack-setup", "")
	if err := r.run(); failureClass(err) != "planted_failure" {
		t.Fatalf("err %v", err)
	}
	r.remove("fail-slack-setup")
	r.remove("calls")
	if err := r.run(); err != nil {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	if strings.Contains(r.calls(), "job drain") {
		t.Fatalf("the resumed run drained the unfinished VM:\n%s", r.calls())
	}
	r.order("systemctl stop hermes-vm@ada.service", "msb remove --force ada", "created with keys", "job fresh", "job slack setup",
		"guest systemctl enable --now hermes-gateway.service")
	if vms := r.read("vms"); !strings.Contains(vms, "ada new-2 Running") || strings.Contains(vms, "new-1") {
		t.Fatalf("vms:\n%s", vms)
	}
}

func TestChangedIdentityBeforeRemovalIsRefused(t *testing.T) {
	r := newRig(t)
	r.stuck() // stop the first run after its preflight
	r.run()
	r.vms("ada someone-else Running")
	r.remove("calls")
	if err := r.run(); err == nil || !strings.Contains(err.Error(), "unexpected_vm_identity") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "msb remove") || strings.Contains(r.calls(), "msb stop") || strings.Contains(r.calls(), "systemctl stop hermes-vm@") {
		t.Fatalf("acted on another VM:\n%s", r.calls())
	}
}

func TestChangedSeedsAreRefused(t *testing.T) {
	r := newRig(t)
	r.write("fail-create", "")
	r.run()
	r.write("data/agents/ada/files/home/.hermes/SOUL.md", "I am someone else.\n")
	r.opts.Kit = r.readKit()
	if err := r.run(); err == nil || !strings.Contains(err.Error(), "seeds_changed") {
		t.Fatalf("err %v", err)
	}
}

func TestCreate(t *testing.T) {
	r := newRig(t)
	r.vms("grace g Stopped")
	r.write("unit-hermes-vm@ada.service", "inactive\n")
	r.opts.Create = true
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	// A creation has no old VM to protect: no drain, removal, seed rules in an old VM or build
	// into the cache before the one that makes the image.
	for _, step := range []string{"job drain", "msb remove", "seed-check.py validate", "docker build cacheonly"} {
		if strings.Contains(r.calls(), step) {
			t.Fatalf("a creation ran %q:\n%s", step, r.calls())
		}
	}
	r.order("docker build load", "created with keys", "systemctl start hermes-vm@ada.service", "job fresh",
		"guest systemctl enable --now hermes-gateway.service")
	if !strings.Contains(r.out.String(), "Ada create: started. Creating Ada's VM from its kit and seeds.") {
		t.Fatalf("output:\n%s", r.out.String())
	}
	// The agent now existed: a second creation is refused, and so is creating over an existing VM.
	if err := r.run(); err == nil || !strings.Contains(err.Error(), "create_refused_agent_existed_before") {
		t.Fatalf("second create: %v", err)
	}
	r2 := newRig(t)
	r2.opts.Create = true
	if err := r2.run(); err == nil || !strings.Contains(err.Error(), "create_refused_vm_exists") {
		t.Fatalf("create over an existing VM: %v", err)
	}
	if strings.Contains(r2.calls(), "msb remove") || strings.Contains(r2.calls(), "msb create") {
		t.Fatalf("acted on the existing VM:\n%s", r2.calls())
	}
}

// An agent whose kit has no Slack and no tools is created without them, and its gateway is
// ready without Slack.
func TestCreateAnAgentWithoutSlack(t *testing.T) {
	r := newRig(t)
	r.withoutSlack()
	r.vms()
	r.write("unit-hermes-vm@ada.service", "inactive\n")
	if kit := r.opts.Kit; kit.Reference != testRef || kit.Hermes != testHermes || kit.Slack != nil || kit.Setup != nil || kit.SeedCheck != nil {
		t.Fatalf("kit %+v", kit)
	}
	r.opts.Create = true
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if strings.Contains(r.calls(), "job slack") || strings.Contains(r.calls(), "job kit") || strings.Contains(r.calls(), "--platform") {
		t.Fatalf("calls:\n%s", r.calls())
	}
	r.order("created with keys: MODEL_API_KEY tmp=", "job fresh", "job ready")
}

// A Slack kit whose agent has no key for both Slack tokens stops before its first start.
func TestASlackAgentWithoutBothTokensStopsBeforeTheFirstStart(t *testing.T) {
	r := newRig(t)
	r.opts.Secrets.Services = r.opts.Secrets.Services[:2]
	if err := r.run(); failureClass(err) != "slack_tokens_not_among_the_agents_keys" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "guest systemctl enable") || strings.Contains(r.calls(), "job slack") {
		t.Fatalf("started, or asked Slack, without both tokens:\n%s", r.calls())
	}
}

// An msb without the catch-all TLS bypass inspects every host with its own authority: the new
// VM is refused before anything is set up in it. A kit with a key for the probe's host is not
// asked, as the answer would prove nothing.
func TestAnMsbThatInspectsEveryHostIsRefused(t *testing.T) {
	r := newRig(t)
	r.write("answer-issuer", `{"status": "passed", "organization": "Microsandbox"}`)
	if err := r.run(); !strings.HasPrefix(failureClass(err), "msb_inspects_every_host") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "job fresh") || strings.Contains(r.calls(), "guest systemctl enable") {
		t.Fatalf("went on in a VM whose TLS is inspected:\n%s", r.calls())
	}
	r = newRig(t)
	r.write("fail-issuer", "")
	if err := r.run(); !strings.HasPrefix(failureClass(err), "tls_scope_unproven") {
		t.Fatalf("err %v", err)
	}
	r = newRig(t)
	r.write("answer-issuer", `{"status": "passed", "organization": "Microsandbox"}`)
	r.opts.Secrets.Services[0].Hosts = []string{"ghcr.io"}
	if err := r.run(); err != nil || strings.Contains(r.calls(), "job issuer") {
		t.Fatalf("err %v\n%s", err, r.calls())
	}
}

func TestGenericSeedChecks(t *testing.T) {
	r := newRig(t)
	for name, plant := range map[string][2]string{
		"slack id in soul":       {"data/agents/ada/files/home/.hermes/SOUL.md", "Post in C0DDDDDDDD.\n"},
		"home is a boundary":     {"data/agents/ada/files/home/.hermes/.env", "SLACK_MANAGER=U0EEEEEEEE\nSLACK_HOME_CHANNEL=C0BBBBBBBB\nSLACK_ALLOWED_USERS=U0EEEEEEEE\n"},
		"home is another member": {"data/agents/ada/files/home/.hermes/.env", "SLACK_MANAGER=U0EEEEEEEE\nSLACK_HOME_CHANNEL=U0FFFFFFFF\nSLACK_ALLOWED_USERS=U0EEEEEEEE,U0FFFFFFFF\n"},
		"wide allowlist":         {"data/agents/ada/files/home/.hermes/.env", "SLACK_MANAGER=U0EEEEEEEE\nSLACK_HOME_CHANNEL=C0DDDDDDDD\nSLACK_ALLOWED_USERS=*\n"},
		"no manager":             {"data/agents/ada/files/home/.hermes/.env", "SLACK_HOME_CHANNEL=C0DDDDDDDD\nSLACK_ALLOWED_USERS=U0EEEEEEEE\n"},
		"manager not allowed":    {"data/agents/ada/files/home/.hermes/.env", "SLACK_MANAGER=U0EEEEEEEE\nSLACK_HOME_CHANNEL=C0DDDDDDDD\nSLACK_ALLOWED_USERS=U0FFFFFFFF\n"},
		"repeated key":           {"data/agents/ada/files/home/.hermes/.env", "SLACK_MANAGER=U0EEEEEEEE\nSLACK_HOME_CHANNEL=C0DDDDDDDD\nSLACK_HOME_CHANNEL=C0DDDDDDDD\nSLACK_ALLOWED_USERS=U0EEEEEEEE\n"},
		"overlap":                {"data/agents/ada/files/home/.hermes/config.yaml", "model: y\n"},
		"a malformed workspace":  {"data/agents/ada/slack.env", "SLACK_WORKSPACE=nope\n"},
	} {
		t.Run(name, func(t *testing.T) {
			before, _ := os.ReadFile(r.path(plant[0]))
			r.write(plant[0], plant[1])
			defer func() {
				if before == nil {
					r.remove(plant[0])
				} else {
					os.WriteFile(r.path(plant[0]), before, 0o644)
				}
			}()
			if _, err := ReadKit(r.reg, "ada"); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	// The negative control: the untouched kit passes.
	if _, err := ReadKit(r.reg, "ada"); err != nil {
		t.Fatal(err)
	}
}

func TestAnOpenReplacementBlocksARecreate(t *testing.T) {
	r := newRig(t)
	os.MkdirAll(filepath.Join(r.agent.State, "ada", "current"), 0o700)
	if err := r.run(); err == nil || !strings.Contains(err.Error(), "other_maintenance_pending") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "job") || strings.Contains(r.calls(), "systemctl stop") {
		t.Fatalf("acted:\n%s", r.calls())
	}
}

// A VM whose process is still alive after its stop is never removed.
func TestARunningVMIsNeverRemoved(t *testing.T) {
	r := newRig(t)
	r.agent.Timing.StopWait = time.Millisecond
	r.vmProcess()
	if err := r.run(); err == nil || !strings.Contains(err.Error(), "vm_still_running") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "msb remove") {
		t.Fatalf("removed a running VM:\n%s", r.calls())
	}
}

// A run stopped between msb's removal and its receipt has authorized the removal and finds no
// VM: the next run records the removal and goes on. Without the authorization a missing VM is
// never replaced.
func TestARemovalCutOffBeforeItsReceiptIsRecordedByTheNextRun(t *testing.T) {
	for _, interrupted := range []string{"a Ctrl+C in the wait", "a removal that fails after removing"} {
		t.Run(interrupted, func(t *testing.T) {
			r := newRig(t)
			if strings.HasPrefix(interrupted, "a Ctrl+C") {
				r.interruptAt("msb remove")
				if err := r.run(); err != ErrInterrupted {
					t.Fatalf("err %v", err)
				}
				if _, err := os.Stat(r.current("removed.json")); err == nil || strings.Contains(r.read("vms"), "ada") {
					t.Fatal("not the window between the removal and its receipt")
				}
				r.uninterrupted()
			} else {
				r.write("remove-reports-failure", "")
			}
			if err := r.run(); err != nil {
				t.Fatalf("%v\n%s", err, r.calls())
			}
			if strings.Count(r.calls(), "msb remove") != 1 || !strings.Contains(r.read("vms"), "ada new-1 Running") {
				t.Fatalf("calls:\n%s", r.calls())
			}
		})
	}
}

func TestAMissingVMWithoutAnAuthorizedRemovalIsNeverReplaced(t *testing.T) {
	r := newRig(t)
	r.write("fail-create", "")
	r.run()
	os.Remove(r.current("removal-authorized.json"))
	r.remove("fail-create")
	r.remove("calls")
	if err := r.run(); failureClass(err) != "removal_not_authorized" || strings.Contains(r.calls(), "msb create") {
		t.Fatalf("err %v calls:\n%s", err, r.calls())
	}
}

// A run stopped after msb create and before the receipt that names the VM leaves no VM when it
// can still clean up; one that could not (a kill) leaves a VM the next run knows as its own,
// removes and creates again. A reset and a move alike.
func TestACreationCutOffBeforeItsReceiptResumes(t *testing.T) {
	for _, kind := range []string{"reset", "move"} {
		for _, killed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s killed=%v", kind, killed), func(t *testing.T) {
				r := newMigrateRig(t)
				run, receipt := r.run, r.current
				if kind == "move" {
					run, receipt = r.migrate, r.migration
				}
				r.write("ls-fails-after-create", "")
				if killed {
					r.write("fail-second-remove", "") // the cleanup never ran
				}
				if err := run(); failureClass(err) != "new_identity_invalid" {
					t.Fatalf("err %v", err)
				}
				if left := strings.Contains(r.read("vms"), "ada new-1"); left != killed {
					t.Fatalf("a VM is left: %v\n%s", left, r.calls())
				}
				if _, err := os.Stat(receipt("cutover.json")); err == nil {
					t.Fatal("the VM was recorded; not the window under test")
				}
				r.remove("ls-fails-after-create")
				r.remove("fail-second-remove")
				if err := run(); err != nil {
					t.Fatalf("resume: %v\n%s", err, r.calls())
				}
				if !strings.Contains(r.read("vms"), "ada new-2 Running") || strings.TrimSpace(r.read("unit-hermes-vm@ada.service")) != "active" {
					t.Fatalf("vms %s\n%s", r.read("vms"), r.calls())
				}
			})
		}
	}
}

// A new VM that vanished before its gateway ever ran held nothing: it is created again.
func TestANewVMGoneBeforeItsFirstStartIsCreatedAgain(t *testing.T) {
	r := newRig(t)
	r.write("fail-slack-setup", "")
	r.run()
	r.remove("fail-slack-setup")
	r.vms("grace g Stopped")
	r.write("unit-hermes-vm@ada.service", "inactive\n")
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
}

// Recreating a stopped agent never execs into its old VM (an exec would boot it).
func TestAStoppedAgentIsRecreatedWithoutBootingIt(t *testing.T) {
	r := newRig(t)
	r.stopped()
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	before := r.calls()[:strings.Index(r.calls(), "msb remove")]
	if strings.Contains(before, "job") || strings.Contains(before, "guest") || strings.Contains(r.calls(), "BOOTED") {
		t.Fatalf("exec into the stopped VM before its removal:\n%s", before)
	}
	r.order("msb remove", "created with keys", "job fresh")
}

// A failure before removal never starts a VM that was stopped before the recreate: the
// recovery restores only what the run itself stopped.
func TestFailureBeforeRemovalLeavesAStoppedAgentStopped(t *testing.T) {
	r := newRig(t)
	r.stopped()
	r.write("fail-remove", "")
	if err := r.run(); failureClass(err) != "removal_failed" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "systemctl start hermes-vm@") || strings.Contains(r.calls(), "BOOTED") {
		t.Fatalf("started the stopped agent's VM:\n%s", r.calls())
	}
}

// A resumed run decides from the unit as it is now, not from the first run's receipt: started
// by the operator in between, the agent is started again when the resumed run fails.
func TestResumedRunRestartsAnAgentStartedInBetween(t *testing.T) {
	r := newRig(t)
	r.stopped()
	r.write("fail-remove", "")
	if err := r.run(); err == nil {
		t.Fatal("passed")
	}
	// The operator starts the agent; the next run resumes the same transaction.
	r.vms("ada old Running", "grace g Stopped")
	r.write("unit-hermes-vm@ada.service", "active\n")
	r.remove("calls")
	if err := r.run(); err == nil {
		t.Fatal("passed")
	}
	r.order("systemctl stop hermes-vm@ada.service", "msb remove", "systemctl start hermes-vm@ada.service")
}

// A unit systemd is starting again (activating) is up: recovery starts it again.
func TestARestartingUnitCountsAsUp(t *testing.T) {
	r := newRig(t)
	r.write("unit-hermes-vm@ada.service", "activating\n")
	r.write("fail-remove", "")
	if err := r.run(); err == nil {
		t.Fatal("passed")
	}
	r.order("systemctl stop hermes-vm@ada.service", "msb remove", "systemctl start hermes-vm@ada.service")
}

// A resumed activation enables the unit and the gateway again before it waits: a troupe stop
// between the attempts disabled the unit, and the finished agent must start at boot.
func TestResumedActivationEnablesTheUnitAndTheGateway(t *testing.T) {
	r := newRig(t)
	r.write("fail-ready", "")
	if err := r.run(); failureClass(err) != "gateway_not_ready" {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(r.current("activation-attempted.json")); err != nil {
		t.Fatalf("failed before the activation:\n%s", r.calls())
	}
	r.remove("fail-ready")
	r.remove("calls")
	if err := r.run(); err != nil {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	r.order("systemctl enable hermes-vm@ada.service", "guest systemctl enable --now hermes-gateway.service", "job ready")
	if strings.Contains(r.calls(), "msb remove") || strings.Contains(r.calls(), "msb create") || strings.Contains(r.calls(), "job fresh") {
		t.Fatalf("the resumed activation built or checked the VM again:\n%s", r.calls())
	}
}

// The collector pause shares the host's one record with the other lifecycle tools: an earlier
// pause's state wins.
func TestCollectorPauseSharesTheHostRecord(t *testing.T) {
	r := newRig(t)
	os.MkdirAll(r.agent.Paths.Pairs, 0o700)
	record := filepath.Join(r.agent.Paths.Pairs, "collector.json")
	os.WriteFile(record, []byte(`{"previous_state":"active"}`), 0o600)
	r.write("unit-collector.timer", "inactive\n") // stopped by the earlier pause
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if _, err := os.Stat(record); err == nil || !strings.Contains(r.calls(), "systemctl start collector.timer") {
		t.Fatalf("the earlier pause's active timer was not restored:\n%s", r.calls())
	}
	// A timer that was stopped before the run stays stopped.
	r = newRig(t)
	r.write("unit-collector.timer", "inactive\n")
	if err := r.run(); err != nil || strings.Contains(r.calls(), "systemctl start collector.timer") {
		t.Fatalf("err %v\n%s", err, r.calls())
	}
}

func (r *rig) check() error {
	r.t.Helper()
	return r.agent.Check(context.Background(), r.opts)
}

// check proves a recreate would pass and changes nothing: no sudo, receipt, unit or VM change.
func TestCheckChangesNothing(t *testing.T) {
	r := newRig(t)
	if err := r.check(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if r.calls() != "docker build cacheonly\n" {
		t.Fatalf("check ran more than the build into the cache:\n%s", r.calls())
	}
	if _, err := os.Stat(filepath.Join(r.agent.State, "ada")); err == nil {
		entries, _ := os.ReadDir(filepath.Join(r.agent.State, "ada"))
		t.Fatalf("check left state behind: %v", entries)
	}
	if !strings.Contains(r.out.String(), "A reset would pass its preflight now") {
		t.Fatalf("output:\n%s", r.out.String())
	}
}

// check refuses what the recreate's preflight would refuse, before anything changes.
func TestCheckRefusesWhatPreflightWould(t *testing.T) {
	cases := []struct {
		name, want string
		prepare    func(r *rig)
	}{
		{"an image that does not build", "vm_image_build_failed", func(r *rig) { r.write("fail-build", "") }},
		{"no docker CLI", "docker_cli_missing", func(r *rig) { r.withoutDocker() }},
		{"no VM", "vm_missing", func(r *rig) { r.vms() }},
		{"a key that is missing", "secret_model_missing", func(r *rig) { os.Remove(r.opts.Secrets.File(r.opts.Secrets.Services[0])) }},
		{"open run with changed seeds", "seeds_changed", func(r *rig) {
			r.write("fail-remove", "")
			r.run()
			r.opts.Kit.Manifest = append([]byte("changed "), r.opts.Kit.Manifest...)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			c.prepare(r)
			if err := r.check(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v\n%s", err, r.calls())
			}
		})
	}
}

// The Hermes version is the one troupe's record of the kit names, recorded in the preflight
// receipt; a record without a version is refused before any change.
func TestKitReadsTheHermesVersion(t *testing.T) {
	r := newRig(t)
	if r.opts.Kit.Hermes != testHermes {
		t.Fatalf("hermes %q", r.opts.Kit.Hermes)
	}
	record := filepath.Join(registry.KitFolder(r.data, testRef), registry.PublishedFile)
	text, _ := os.ReadFile(record)
	for name, version := range map[string]string{"missing": "", "short": "0.9", "a tag": "v" + testHermes, "trailing text": testHermes + "x", "a branch": "main"} {
		t.Run(name, func(t *testing.T) {
			os.WriteFile(record, []byte(strings.Replace(string(text), `"hermes":"`+testHermes+`"`, `"hermes":"`+version+`"`, 1)), 0o644)
			if _, err := ReadKit(r.reg, "ada"); err == nil || !strings.Contains(err.Error(), "no Hermes version") {
				t.Fatalf("err %v", err)
			}
		})
	}

	r2 := newRig(t)
	r2.write("fail-create", "")
	r2.run()
	var pre map[string]any
	if !readReceipt(r2.current("preflight.json"), &pre) || pre["target_hermes"] != testHermes || pre["old_id"] != "old" {
		t.Fatalf("preflight receipt %v", pre)
	}
}

// The declarations hash covers the records the VM is created from: the agent's (its pinned kit
// and its sizes) and troupe's record of that kit.
func TestDeclarationsCoverTheAgentsAndTheKitsRecords(t *testing.T) {
	r := newRig(t)
	before := r.opts.Kit.Declarations
	rec, _ := r.reg.Record("ada")
	changed := rec
	changed.CPUs = 4
	r.record(changed)
	if r.readKit().Declarations == before {
		t.Fatal("changing the agent's record left the declarations unchanged")
	}
	r.record(rec)
	// The negative control: unchanged records hash the same.
	if r.readKit().Declarations != before {
		t.Fatal("unchanged records hash differently")
	}
	record := filepath.Join(registry.KitFolder(r.data, testRef), registry.PublishedFile)
	text, _ := os.ReadFile(record)
	os.WriteFile(record, []byte(strings.Replace(string(text), `"version":"1.2.0"`, `"version":"1.2.1"`, 1)), 0o644)
	if r.readKit().Declarations == before {
		t.Fatal("changing the kit's record left the declarations unchanged")
	}
}

// A resumed recreate refuses an agent whose record changed since its preflight.
func TestAChangedRecordIsRefusedOnResume(t *testing.T) {
	r := newRig(t)
	r.write("fail-create", "")
	r.run()
	r.remove("fail-create")
	rec, _ := r.reg.Record("ada")
	rec.MemoryGiB = 8
	r.record(rec)
	r.opts.Kit = r.readKit()
	r.remove("calls")
	if err := r.run(); err == nil || !strings.Contains(err.Error(), "declarations_changed") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(r.calls(), "msb create") {
		t.Fatalf("created from a changed record:\n%s", r.calls())
	}
}

// The example kit in this repository, kept as troupe keeps a kit, reads as a complete kit.
func TestTheExampleKitReads(t *testing.T) {
	example, err := filepath.Abs("../../examples/kit")
	if err != nil {
		t.Fatal(err)
	}
	const reference = "registry.example.com/kits/coder:1.2.0"
	data := t.TempDir()
	kit := registry.KitFolder(data, reference)
	write := func(path, text string) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	err = filepath.Walk(example, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(example, path)
		// troupe keeps the label's files and the templates at the folder's top.
		rel = strings.TrimPrefix(strings.TrimPrefix(rel, "troupe/"), "templates/")
		text, err := os.ReadFile(path)
		if err == nil {
			write(filepath.Join(kit, rel), string(text))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(kit, registry.PublishedFile), `{"reference":"`+reference+`","type":"coder","version":"1.2.0","hermes":"0.22.2","format":2}`)
	folder := filepath.Join(data, "agents", "ada")
	write(filepath.Join(folder, "files/home/.hermes/.env"), "SLACK_MANAGER=U0EEEEEEEE\nSLACK_HOME_CHANNEL=U0EEEEEEEE\nSLACK_ALLOWED_USERS=U0EEEEEEEE\n")
	write(filepath.Join(folder, "files/home/.hermes/SOUL.md"), "I am Ada.\n")
	write(filepath.Join(folder, "slack.env"), "SLACK_WORKSPACE=\n")
	if err := registry.WriteRecord(folder, registry.Record{Reference: reference, Type: "coder", Version: "1.2.0", CreatedAt: "2026-01-02T03:04:05Z",
		DisplayName: "Ada", CPUs: 4, MemoryGiB: 6, RootGiB: 50, DockerGiB: 10, Services: []string{"model", "slack-bot", "slack-app"}}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadKit(registry.Registry{Data: data}, "ada")
	if err != nil {
		t.Fatal(err)
	}
	if got.Hermes != "0.22.2" || got.Base != kit || got.Slack == nil || len(got.Slack.Scopes) == 0 || got.ConfigSHA == "" || got.DockerGiB != 10 {
		t.Fatalf("kit %+v", got)
	}
}

// An image that does not build stops the run before anything is stopped or removed, and a
// resumed run that has not removed the old VM builds again first.
func TestAFailingImageBuildStopsBeforeRemoval(t *testing.T) {
	r := newRig(t)
	r.write("fail-build", "")
	if err := r.run(); failureClass(err) != "vm_image_build_failed" {
		t.Fatalf("err %v\n%s", err, r.calls())
	}
	for _, step := range []string{"job drain", "systemctl stop hermes-vm@", "msb stop", "msb remove", "msb create"} {
		if strings.Contains(r.calls(), step) {
			t.Fatalf("%s ran after a failed build:\n%s", step, r.calls())
		}
	}
	if _, err := os.Stat(r.current("preflight.json")); err == nil {
		t.Fatal("a refused preflight left a receipt")
	}
	// Interrupted before the removal, then the image stops building: the resumed run refuses.
	r = newRig(t)
	r.stuck()
	r.run()
	r.write("fail-build", "")
	r.remove("calls")
	if err := r.run(); failureClass(err) != "vm_image_build_failed" {
		t.Fatalf("resume: %v\n%s", err, r.calls())
	}
	if strings.Contains(r.calls(), "msb remove") || strings.Contains(r.calls(), "msb create") {
		t.Fatalf("removed or created after a failed build:\n%s", r.calls())
	}
}

// withoutDocker removes the fake docker and every PATH folder holding a docker, keeping the rest.
func (r *rig) withoutDocker() {
	r.remove("bin/docker")
	var kept []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(dir, "docker")); err != nil {
			kept = append(kept, dir)
		}
	}
	r.t.Setenv("PATH", strings.Join(kept, string(os.PathListSeparator)))
}

func TestSelfTestShowsTheReplyEscaped(t *testing.T) {
	r := newRig(t)
	r.write("answer-selftest", `{"status": "passed", "reply": "I am \u001b[31mready\n\u202e now, café"}`)
	if err := r.agent.SelfTest(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := r.out.String()
	if !strings.Contains(out, `Ada answered: I am \u001b[31mready \u202e now, caf\u00e9`) || strings.ContainsAny(out, "\x1b\u202eé") {
		t.Fatalf("output %q", out)
	}
	// A Slack agent is pointed to Slack, where it is checked end to end; another to troupe chat.
	if !strings.Contains(out, "Say hi in Slack: its manager sends @Ada a DM; it should answer there (in this terminal: troupe chat ada)") {
		t.Fatalf("output %q", out)
	}
	r.out.Reset()
	r.agent.Slack = false
	if err := r.agent.SelfTest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out := r.out.String(); !strings.Contains(out, "Talk to it: troupe chat ada") || strings.Contains(out, "Slack") {
		t.Fatalf("output %q", out)
	}
}

func TestSelfTestFailureNamesTheCause(t *testing.T) {
	for answer, want := range map[string]string{
		`{"status": "failed", "class": "key_rejected"}`: "key_rejected; the provider refused the agent's key; set it again with troupe secret set ada SERVICE",
		`{"status": "failed", "class": "\u001b[2Jx"}`:   "unknown; the turn failed",
		`not json`: "selftest_failed; the turn failed",
	} {
		t.Run(want[:10], func(t *testing.T) {
			r := newRig(t)
			r.write("answer-selftest", answer)
			err := r.agent.SelfTest(context.Background())
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "The agent is created") {
				t.Fatalf("err %v", err)
			}
		})
	}
}

// deleteRig is ada with every record troupe keeps of an agent, beside grace's.
func deleteRig(t *testing.T) (*rig, string, []string) {
	r := newRig(t)
	home := r.path("home")
	records := []string{
		filepath.Join(home, ".local/state/credentials/ada/model.cred"),
		filepath.Join(r.agent.State, "ada/reseed/completed/x/ready.json"),
		r.path("ada-updates/ada-state.zip"),
		r.path("live-apply/ada/plan.json"),
		filepath.Join(home, ".local/state/troupe/ada/create.log"),
	}
	for _, path := range records {
		rel, _ := filepath.Rel(r.dir, path)
		r.write(rel, "x")
	}
	r.write("live-apply/grace/plan.json", "x")
	r.write("home/.local/state/credentials/grace/model.cred", "x")
	return r, filepath.Join(r.data, "agents/ada"), records
}

func TestDeleteRemovesTheAgentAndEveryRecordOfIt(t *testing.T) {
	r, folder, records := deleteRig(t)
	if err := r.agent.Delete(context.Background(), folder); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	// No drain: the unit goes first, so systemd does not start the VM again while it is removed.
	r.order("systemctl disable --now hermes-vm@ada.service", "msb remove --force ada", "msb image remove troupe.local/ada:vm")
	if strings.Contains(r.calls(), "job") || strings.Contains(r.calls(), "grace") {
		t.Fatalf("calls:\n%s", r.calls())
	}
	for _, path := range append(records, folder, filepath.Join(r.agent.State, "ada")) {
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("%s remains", path)
		}
	}
	// Another agent's records and the kept kit stay.
	for _, path := range []string{"live-apply/grace/plan.json", "home/.local/state/credentials/grace/model.cred", "data/kits"} {
		if _, err := os.Stat(r.path(path)); err != nil {
			t.Fatalf("%s was removed", path)
		}
	}
	if !strings.Contains(r.out.String(), "revoke the keys ada used at their providers") {
		t.Fatalf("output %s", r.out.String())
	}
}

// With no folder named, the agent's own folder stays.
func TestDeleteWithoutAFolderKeepsIt(t *testing.T) {
	r, folder, _ := deleteRig(t)
	if err := r.agent.Delete(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(folder, registry.AgentFile)); err != nil {
		t.Fatal("removed the agent's folder")
	}
}

func TestAnInterruptedDeleteFinishesWhenRunAgain(t *testing.T) {
	r, folder, records := deleteRig(t)
	r.write("fail-remove", "")
	if err := r.agent.Delete(context.Background(), folder); err == nil || !strings.Contains(err.Error(), "vm_remove_failed") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(records[0]); err != nil {
		t.Fatal("keys removed before the VM")
	}
	r.remove("fail-remove")
	if err := r.agent.Delete(context.Background(), folder); err != nil {
		t.Fatal(err)
	}
	// With no VM left, a further run only clears what remains.
	r.remove("calls")
	if err := r.agent.Delete(context.Background(), folder); err != nil || strings.Contains(r.calls(), "msb remove") {
		t.Fatalf("err %v\n%s", err, r.calls())
	}
}

func TestChatAttachesHermesToTheTerminalOfARunningAgent(t *testing.T) {
	r := newRig(t)
	for profile, want := range map[string]string{"": "hermes --tui", "admin": "hermes -p admin --tui"} {
		if err := r.agent.Chat(context.Background(), profile, Terminal{os.Stdin, os.Stdout, os.Stderr}); err != nil {
			t.Fatalf("%v\n%s", err, r.calls())
		}
		if !r.has("msb exec --workdir /home/agent/workspace --tty ada -- /home/agent/.local/bin/" + want) {
			t.Fatalf("calls:\n%s", r.calls())
		}
	}
}

func TestAStoppedAgentIsNeverBootedByATerminal(t *testing.T) {
	for name, prepare := range map[string]func(r *rig){
		"vm stopped":   func(r *rig) { r.vms("ada old Stopped") },
		"unit stopped": func(r *rig) { r.write("unit-hermes-vm@ada.service", "inactive\n") },
		"no vm":        func(r *rig) { r.vms() },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			prepare(r)
			terminal := Terminal{os.Stdin, os.Stdout, os.Stderr}
			for _, err := range []error{r.agent.Chat(context.Background(), "", terminal), r.agent.LinkWhatsApp(context.Background(), terminal)} {
				if err == nil || !strings.Contains(err.Error(), "start it first: troupe start ada") {
					t.Fatalf("err %v", err)
				}
			}
			if strings.Contains(r.calls(), "exec") {
				t.Fatal("opened a chat that would boot the VM behind troupe")
			}
		})
	}
}

func TestAnAgentsFirstSlackSetupPinsItsWorkspace(t *testing.T) {
	r := newRig(t)
	r.write("data/agents/ada/slack.env", "SLACK_WORKSPACE=\n")
	r.write("data/agents/ada/files/home/.hermes/.env", "SLACK_MANAGER=U0EEEEEEEE\nSLACK_HOME_CHANNEL=U0EEEEEEEE\nSLACK_ALLOWED_USERS=U0EEEEEEEE\n")
	r.vms()
	r.write("unit-hermes-vm@ada.service", "inactive\n")
	r.write("answer-slack-setup", `{"status": "passed", "team": "T0LEARNED"}`)
	// No boundary channel is set on this machine, so none is sent: an empty one would pass vacuously.
	unbounded := registry.Registry{Data: r.data}
	kit, err := ReadKit(unbounded, "ada")
	if err != nil {
		t.Fatal(err)
	}
	if kit.Slack == nil || kit.Slack.Team != "" || kit.Slack.File != filepath.Join(r.data, "agents/ada/slack.env") {
		t.Fatalf("slack %+v", kit.Slack)
	}
	var request struct {
		Home     map[string]string `json:"home"`
		Boundary map[string]string `json:"boundary"`
		Tokens   any               `json:"tokens"`
	}
	json.Unmarshal(kit.slackRequest(), &request)
	if len(request.Boundary) != 0 || request.Home["scope_id"] != "" || request.Tokens != nil {
		t.Fatalf("request %+v", request)
	}
	r.opts.Kit, r.opts.Create = kit, true
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if got, _ := os.ReadFile(filepath.Join(r.data, "agents/ada/slack.env")); !strings.Contains(string(got), "SLACK_WORKSPACE=T0LEARNED\n") {
		t.Fatalf("slack.env %q", got)
	}
	if !strings.Contains(r.out.String(), "Pinned to the Slack workspace T0LEARNED") {
		t.Fatalf("output %s", r.out.String())
	}
	// What the VM says is bounded before it becomes part of the record.
	if err := kit.recordWorkspace("T" + strings.Repeat("A", 32)); err == nil {
		t.Fatal("recorded a workspace ID of any length")
	}
	// The machine's boundary settings apply as they are when the kit is read, even ones set after
	// the agent was created.
	bounded, err := ReadKit(registry.Registry{Data: r.data, Boundary: [2]string{"C0PUBLIC1", ""}}, "ada")
	if err != nil {
		t.Fatal(err)
	}
	request.Boundary = nil
	json.Unmarshal(bounded.slackRequest(), &request)
	if len(request.Boundary) != 1 || request.Boundary["public"] != "C0PUBLIC1" {
		t.Fatalf("boundary %+v", request.Boundary)
	}
	// Read again, the agent is now held to that workspace.
	again, err := ReadKit(unbounded, "ada")
	if err != nil || again.Slack.Team != "T0LEARNED" {
		t.Fatalf("again %+v %v", again.Slack, err)
	}
	// A setup that names no workspace leaves the agent unpinned and stops.
	r = newRig(t)
	r.write("data/agents/ada/slack.env", "SLACK_WORKSPACE=\n")
	r.opts.Kit = r.readKit()
	if err := r.run(); failureClass(err) != "slack_workspace_not_recorded" {
		t.Fatalf("err %v", err)
	}
}

// The kit's setup learns the owner's time zone with the agent's name.
func TestTheSetupRequestCarriesTheTimeZone(t *testing.T) {
	r := newRig(t)
	r.opts.Timezone = "Europe/Paris"
	if err := r.run(); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if sent := r.read("sent-kit-setup.py-run"); !strings.Contains(sent, `{"agent":"ada","timezone":"Europe/Paris"}`) {
		t.Fatal("the request lacks the time zone")
	}
}

// The link runs the tool of the kit's image on Hermes's own Python, on the operator's terminal.
func TestLinkWhatsAppRunsTheKitsTool(t *testing.T) {
	r := newRig(t)
	if err := r.agent.LinkWhatsApp(context.Background(), Terminal{os.Stdin, os.Stdout, os.Stderr}); err != nil {
		t.Fatalf("%v\n%s", err, r.calls())
	}
	if calls := r.calls(); !strings.Contains(calls, "--tty ada -- sh -c") || !strings.Contains(calls, "/usr/bin/python3 /opt/hermes /usr/share/troupe/tools/whatsapp-link.py") {
		t.Fatalf("calls:\n%s", r.calls())
	}
	// Ended early, it leaves the gateway running whatever became of the tool.
	r.write("fail-tty", "")
	if err := r.agent.LinkWhatsApp(context.Background(), Terminal{os.Stdin, os.Stdout, os.Stderr}); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("err %v", err)
	}
	r.order("whatsapp-link.py", "guest systemctl enable --now hermes-gateway.service")
}
