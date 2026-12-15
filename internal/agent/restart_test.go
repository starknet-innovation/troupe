package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// restartHost adds a gateway stand-in to an updateHost: a sleep process the real guest job
// signals, the gateway's service in the VM as its systemd shows it, and a state.db with a
// session whose skill index the confirmation reads.
type restartHost struct {
	*updateHost
	stubs string
	// onRestart runs when the stand-in gateway's service has started its new process.
	onRestart func()
}

func newRestartHost(t *testing.T) *restartHost {
	t.Helper()
	h := &restartHost{updateHost: newUpdateHost(t), stubs: os.Getenv("TROUPE_TEST_STUBS")}
	h.service(100, 0)
	h.writeAt(filepath.Join(h.stubs, "runtime.json"), `{"gateway_state": "running", "platforms": {"slack": {"state": "connected"}}}`)
	h.agent.Paths.Pairs = filepath.Join(h.dir, "pairs")
	h.agent.Timing.Restart = RestartTiming{Wait: 5 * time.Second, Outstanding: 200 * time.Millisecond,
		Poll: 20 * time.Millisecond, Settle: 20 * time.Millisecond, Index: 2 * time.Second, IndexPoll: 20 * time.Millisecond}
	h.session("- review: Review PRs.")
	return h
}

// service sets what the VM's systemd says of the gateway's service: active, with this main
// process and this many restarts.
func (h *restartHost) service(pid, restarts int) {
	h.write("gw.new", fmt.Sprintf("ActiveState=active\nMainPID=%d\nNRestarts=%d\nExecMainStartTimestampMonotonic=%d\n", pid, restarts, pid))
	os.Rename(h.path("gw.new"), h.path("gw"))
}

// gateway starts a stand-in gateway; when the guest job's SIGUSR1 ends it, systemd's restart
// is simulated: a new process, a counted restart and a new main PID.
func (h *restartHost) gateway(restartOnSignal bool) {
	h.t.Helper()
	old := exec.Command("sleep", "300")
	if err := old.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.writeAt(filepath.Join(h.stubs, "pid"), fmt.Sprint(old.Process.Pid))
	stopped, done := make(chan struct{}), make(chan struct{})
	var replacement *exec.Cmd
	go func() {
		defer close(done)
		old.Wait()
		select {
		case <-stopped: // the test ended; write nothing into its removed folders
			return
		default:
		}
		if !restartOnSignal {
			return
		}
		replacement = exec.Command("sleep", "300")
		replacement.Start()
		h.writeAt(filepath.Join(h.stubs, "pid"), fmt.Sprint(replacement.Process.Pid))
		h.service(101, 1)
		if h.onRestart != nil {
			h.onRestart()
		}
	}()
	h.t.Cleanup(func() {
		close(stopped)
		old.Process.Kill()
		<-done
		if replacement != nil && replacement.Process != nil {
			replacement.Process.Kill()
			replacement.Wait()
		}
	})
}

// session writes a state.db whose newest session (started in the future, so after any
// signal) has a skill index with these lines.
func (h *restartHost) session(index string) {
	h.t.Helper()
	db := filepath.Join(h.live, "state.db")
	os.Remove(db)
	script := `import sqlite3, sys
c = sqlite3.connect(sys.argv[1])
c.execute('create table sessions (id text, source text, started_at real, system_prompt_hash text)')
c.execute('create table system_prompts (hash text, prompt text)')
c.execute("insert into system_prompts values ('h', ?)", (sys.argv[2],))
c.execute("insert into sessions values ('s1', 'cron', 4102444800, 'h')")
c.commit()`
	if out, err := exec.Command("python3", "-c", script, db, "Skills:\n"+index+"\n").CombinedOutput(); err != nil {
		h.t.Fatalf("state.db: %v %s", err, out)
	}
}

func receipts(t *testing.T) []string {
	found, _ := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".local/state/live-apply/ada/*/summary.txt"))
	return found
}

func TestRestartWaitsAndConfirms(t *testing.T) {
	h := newRestartHost(t)
	h.gateway(true)
	if err := h.agent.Restart(context.Background()); err != nil {
		t.Fatalf("%v\n%s%s", err, h.out.String(), h.err.String())
	}
	if !strings.Contains(h.out.String(), "Ada restart: ok") {
		t.Fatalf("output:\n%s", h.out.String())
	}
	if summary := readSummaryFile(receipts(t)[0]); summary["status"] != "passed" {
		t.Fatalf("summary %v", summary)
	}
}

// A restart still finishing work is pending, not failed; the next command confirms it first,
// and refuses while it is still pending.
func TestPendingRestartIsConfirmedByTheNextCommand(t *testing.T) {
	h := newRestartHost(t)
	h.gateway(false) // the gateway ends but its unit never counts a restart
	h.agent.Timing.Restart.Wait = 200 * time.Millisecond
	if err := h.agent.Restart(context.Background()); !errors.Is(err, ErrPending) || h.agent.Report(err) != 3 {
		t.Fatalf("a pending restart is ErrPending and exits 3: %v", err)
	}
	if !strings.Contains(h.out.String(), "restart: waiting") || readSummaryFile(receipts(t)[0])["status"] != "pending" {
		t.Fatalf("output:\n%s", h.out.String())
	}
	err := h.agent.Restart(context.Background())
	if !strings.HasPrefix(failureClass(err), "pending") {
		t.Fatalf("next command while pending: %v", err)
	}
	// The restart completes, here through a stop and start that reset systemd's restart count:
	// a new gateway process is the evidence, and the next command confirms it first.
	h.service(101, 0)
	h.writeAt(filepath.Join(h.stubs, "pid"), fmt.Sprint(os.Getpid())) // a new, running gateway
	h.out.Reset()
	if err := h.agent.confirmOutstanding(context.Background()); err != nil || !strings.Contains(h.out.String(), "outstanding: ok") {
		t.Fatalf("earlier restart not confirmed: %v\n%s%s", err, h.out.String(), h.err.String())
	}
	if readSummaryFile(receipts(t)[0])["status"] != "passed" {
		t.Fatal("the earlier receipt was not marked passed")
	}
}

func TestCutOffWorkIsReportedAsInterrupted(t *testing.T) {
	h := newRestartHost(t)
	h.writeAt(filepath.Join(h.stubs, "executions.json"), `[{"id": "e1", "job_id": "watch", "status": "running"}]`)
	h.writeAt(filepath.Join(h.stubs, "statuses.json"), `{"e1": "unknown"}`)
	h.gateway(true)
	err := h.agent.Restart(context.Background())
	if !strings.HasPrefix(failureClass(err), "interrupted") || readSummaryFile(receipts(t)[0])["status"] != "interrupted" {
		t.Fatalf("err %v", err)
	}
	// Reported once: the next command does not block on it.
	h.writeAt(filepath.Join(h.stubs, "executions.json"), `[]`)
	h.gateway(true)
	if err := h.agent.confirmOutstanding(context.Background()); err != nil {
		t.Fatalf("an interrupted earlier restart blocked: %v", err)
	}
}

func TestIndexMustShowAddedSkills(t *testing.T) {
	h := newRestartHost(t)
	h.installAll()
	h.seed("base", "skills/triage/SKILL.md", "---\nname: triage\ndescription: Triage.\n---\n")
	h.gateway(true)
	err := h.agent.applyPlan(context.Background(), h.plan(Skills))
	if failureClass(err) != "skill_not_indexed triage" {
		t.Fatalf("err %v", err)
	}
	h2 := newRestartHost(t)
	h2.installAll()
	h2.seed("base", "skills/triage/SKILL.md", "---\nname: triage\ndescription: Triage.\n---\n")
	h2.session("- review: Review PRs.\n- triage: Triage.")
	h2.gateway(true)
	if err := h2.agent.applyPlan(context.Background(), h2.plan(Skills)); err != nil {
		t.Fatalf("%v\n%s", err, h2.err.String())
	}
}

// A receipt the earlier bash operator left (its plan.json and restart.env formats) is still
// confirmed before new changes.
func TestEarlierOperatorReceiptIsConfirmed(t *testing.T) {
	h := newRestartHost(t)
	receipt := filepath.Join(os.Getenv("HOME"), ".local/state/live-apply/ada/20261001T120000Z")
	h.writeAt(filepath.Join(receipt, "plan.json"), `{"id": "a1b2c3d4e5f6", "agent": "ada", "commit": "abc", "restart": true,
  "files": {}, "removals": [], "added_skills": [], "removed_skills": [], "notes": [], "running": [], "harvest": {}}`)
	h.writeAt(filepath.Join(receipt, "restart.env"), "restarts=0\nold_pid=100\nstart_epoch=1759320000\n")
	h.writeAt(filepath.Join(receipt, "summary.txt"), "status=signalled\nstage=signalled\nexit_status=0\n")
	h.writeAt(filepath.Join(receipt, "others-before.txt"), "Id=other.service\nMainPID=42\nActiveState=active\n")
	h.writeAt(filepath.Join(receipt, "running.json"), "[]")
	h.service(101, 1)
	h.writeAt(filepath.Join(h.stubs, "pid"), fmt.Sprint(os.Getpid()))
	if err := h.agent.confirmOutstanding(context.Background()); err != nil {
		t.Fatalf("%v\n%s%s", err, h.out.String(), h.err.String())
	}
	if readSummaryFile(filepath.Join(receipt, "summary.txt"))["status"] != "passed" {
		t.Fatal("the earlier receipt was not confirmed")
	}
}

// A restart that adds or removes no skill needs no new session: an idle agent starts none.
func TestPlainRestartNeedsNoNewSession(t *testing.T) {
	h := newRestartHost(t)
	os.Remove(filepath.Join(h.live, "state.db"))
	h.gateway(true)
	if err := h.agent.Restart(context.Background()); err != nil {
		t.Fatalf("%v\n%s%s", err, h.out.String(), h.err.String())
	}
}

// A refused signal restarts nothing and leaves nothing for later commands to wait on.
func TestRefusedSignalLeavesNothingOutstanding(t *testing.T) {
	h := newRestartHost(t)
	h.gateway(true)
	h.write("answer-update-signal", `{"status": "failed", "class": "gateway_pid_changed"}`+"\n")
	h.write("exit-update-signal", "1")
	if err := h.agent.Restart(context.Background()); !strings.HasPrefix(failureClass(err), "signal_refused") {
		t.Fatalf("err %v", err)
	}
	if found, _ := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".local/state/live-apply/ada/*/restart.env")); len(found) != 0 {
		t.Fatalf("a refused signal left a tracked restart: %v", found)
	}
	if err := h.agent.confirmOutstanding(context.Background()); err != nil {
		t.Fatalf("a refused signal blocks later commands: %v", err)
	}
}

// A restart confirmed late does not fail because a VM restarted since.
func TestLateConfirmationIgnoresLaterChanges(t *testing.T) {
	h := newRestartHost(t)
	h.gateway(false)
	h.agent.Timing.Restart.Wait = 100 * time.Millisecond
	if err := h.agent.Restart(context.Background()); !errors.Is(err, ErrPending) {
		t.Fatalf("err %v", err)
	}
	// Hours later: the restart happened, and the VM's own process changed meanwhile.
	h.writeAt(filepath.Join(h.stubs, "pid"), fmt.Sprint(os.Getpid()))
	h.service(101, 0)
	h.write("vm-units", "Id=hermes-vm@ada.service\nMainPID=43\nActiveState=active\n")
	if err := h.agent.confirmOutstanding(context.Background()); err != nil {
		t.Fatalf("late confirmation failed on a later change: %v", err)
	}
}

// A graceful restart replaces the gateway's process only: a VM whose own process changed with
// it, this agent's included, fails the restart.
func TestAVMThatRestartedFailsTheRestart(t *testing.T) {
	h := newRestartHost(t)
	h.onRestart = func() { h.write("vm-units", "Id=hermes-vm@ada.service\nMainPID=43\nActiveState=active\n") }
	h.gateway(true)
	if err := h.agent.Restart(context.Background()); failureClass(err) != "a_vm_restarted" {
		t.Fatalf("err %v\n%s%s", err, h.out.String(), h.err.String())
	}
	if summary := readSummaryFile(receipts(t)[0]); summary["status"] != "failed" {
		t.Fatalf("summary %v", summary)
	}
}

// A restart needs a running gateway, by its service in the VM: a stopped agent is refused, and
// its VM is never booted to ask.
func TestRestartRefusesAnAgentWhoseGatewayIsNotRunning(t *testing.T) {
	for name, prepare := range map[string]func(h *restartHost){
		"stopped VM":      func(h *restartHost) { h.stopped() },
		"stopped service": func(h *restartHost) { h.write("gw", "ActiveState=inactive\nMainPID=0\n") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newRestartHost(t)
			prepare(h)
			err := h.agent.Restart(context.Background())
			if failureClass(err) != "the gateway is not running; start it with: troupe start ada" || strings.Contains(h.calls(), "BOOTED") {
				t.Fatalf("err %v\n%s", err, h.calls())
			}
			if len(receipts(t)) != 0 {
				t.Fatal("a refused restart left a receipt")
			}
		})
	}
}
