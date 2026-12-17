package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/starknet-innovation/troupe/internal/guard"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
)

// machine is a fake host: sudo, systemctl, msb, docker and systemd-creds are scripts on PATH
// that keep their state in files of one folder and append every call that changes something to
// calls (interruptAt presses Ctrl+C when a call is logged). Tests plant fail-X files to make a call fail and answer-JOB files to choose what a
// guest job prints.
//
//	vms                 one VM per line: NAME ID Running|Stopped (what msb ls lists)
//	sizes-NAME          "CPUS MEMORY_MIB", what msb inspect prints; absent, inspect fails
//	secrets-NAME        one "VARIABLE HOST,HOST" per secret msb holds for the VM
//	unit-UNIT           a host unit's state (absent: inactive)
//	gw, gw-enabled      the gateway's service in ada's VM, as the VM's systemd shows it
//	vm-units            what systemctl show hermes-vm@*.service prints
//
// Guest jobs are logged as "job NAME ARGS" and pass, unless fail-KEY or answer-KEY (with
// exit-KEY) exists; KEY is the job, with its action for kit, slack, backup, update and drain
// cancel (slack-setup, kit-setup.py-run, drain-cancel); what the job was sent (its files, as a
// tar) is kept in sent-KEY. Drain answers are a queue:
// drain-1.json, drain-2.json, ... then the last repeats. With real-jobs the job's own script
// runs on this machine instead. An exec into a stopped VM does what msb's does: it boots the VM
// with the secrets its own environment holds, runs the command and stops the VM again, logged as
// BOOTED with those values; with a declared secret missing from the environment it fails, logged
// as BOOT REFUSED. power-off-KEY makes a VM power itself off after that job.
type machine struct {
	t   *testing.T
	dir string
	// ctx is the command's context; interruptAt replaces it.
	ctx context.Context
}

const fakeLib = `d=$(dirname "$0")/..
[ -f "$d/test-env" ] && . "$d/test-env"
log() {
  echo "$*" >> "$d/calls"
  if [ -f "$d/interrupt-at" ] && [ ! -f "$d/interrupt-now" ]; then
    case "$*" in *"$(cat "$d/interrupt-at")"*) : > "$d/interrupt-now"; until [ -f "$d/interrupted" ]; do sleep 0.01; done ;; esac
  fi
}
status() { awk -v n="$1" '$1==n{print $3}' "$d/vms"; }
setstatus() { awk -v n="$1" -v s="$2" '$1==n{$3=s}1' "$d/vms" > "$d/vms.new" && mv "$d/vms.new" "$d/vms"; }
gateway() { printf 'ActiveState=%s\nMainPID=%s\nNRestarts=0\nExecMainStartTimestampMonotonic=%s\n' "$1" "$2" "$2" > "$d/gw"; }
gatewayup() {
  n=$(( $(cat "$d/gw-starts" 2>/dev/null || echo 0) + 1 )); echo $n > "$d/gw-starts"
  if [ -f "$d/gateway-stays-down" ]; then gateway inactive 0; else gateway active $((5000 + n)); fi
}
# boot starts a listed VM; its systemd starts the gateway when that is enabled.
boot() {
  [ -n "$(status "$1")" ] || return 1
  setstatus "$1" Running
  if [ -f "$d/gw-enabled" ]; then gatewayup; else gateway inactive 0; fi
}
# halt stops a VM, unless survives-stops still counts stops it outlives.
halt() {
  left=$(cat "$d/survives-stops" 2>/dev/null || echo 0)
  if [ "$left" -gt 0 ]; then echo $((left - 1)) > "$d/survives-stops"; return; fi
  setstatus "$1" Stopped; gateway inactive 0
}
`

const fakeSystemctl = `#!/bin/sh
. "$(dirname "$0")/lib.sh"
cmd=$1; shift; now=
[ "$1" = --now ] && { now=" --now"; shift; }
case "$cmd" in
  is-active) cat "$d/unit-$1" 2>/dev/null || echo inactive; exit 0 ;;
  show) case "$*" in *"hermes-vm@*"*) cat "$d/vm-units" ;; *) echo 0 ;; esac; exit 0 ;;
esac
log "systemctl $cmd$now $1"
up=; down=
case "$cmd$now" in start|"enable --now") up=1 ;; stop|"disable --now") down=1 ;; esac
case "$1" in
  hermes-vm@*)
    [ -f "$d/fail-unit-$cmd" ] && exit 1
    [ -f "$d/fail-unit-$cmd-once" ] && { rm "$d/fail-unit-$cmd-once"; exit 1; }
    vm=${1#hermes-vm@}; vm=${vm%.service}
    # As msb start does, the unit's start refuses a VM that already runs outside it.
    if [ -n "$up" ] && [ "$(cat "$d/unit-$1" 2>/dev/null)" != active ] && [ "$(status "$vm")" = Running ]; then log "START OF A RUNNING VM"; exit 1; fi
    if [ -n "$up" ]; then boot "$vm" || exit 1; echo active > "$d/unit-$1"; fi
    if [ -n "$down" ]; then echo inactive > "$d/unit-$1"; [ -f "$d/unit-stop-leaves-vm" ] || halt "$vm"; fi ;;
  *)
    [ -n "$up" ] && echo active > "$d/unit-$1"
    [ -n "$down" ] && echo inactive > "$d/unit-$1" ;;
esac
exit 0
`

const fakeSudo = `#!/bin/sh
d=$(dirname "$0")/..
echo "sudo $*" >> "$d/calls"
if [ "$1" = "-v" ]; then exit "$(cat "$d/sudo-exit" 2>/dev/null || echo 0)"; fi
if [ "$1" = "-n" ] && [ "$2" = "-v" ]; then exit 0; fi
if [ "$1" = "-n" ] && [ "$2" = "true" ]; then [ -f "$d/sudo-nopasswd" ]; exit; fi
shift
exec "$@"
`

const fakeMsb = `#!/bin/sh
. "$(dirname "$0")/lib.sh"
all="$*"
answer() {
  if [ -f "$d/answer-$1" ]; then cat "$d/answer-$1"; exit "$(cat "$d/exit-$1" 2>/dev/null || echo 0)"; fi
}
case "$1" in
  ls)
    if [ -f "$d/ls-fails-after-create" ] && [ -s "$d/created" ] && [ ! -f "$d/ls-failed" ]; then : > "$d/ls-failed"; exit 1; fi
    if [ -f "$d/ls.json" ]; then cat "$d/ls.json"; exit 0; fi
    awk 'BEGIN{printf "["} {printf "%s{\"name\":\"%s\",\"created_at\":\"%s\",\"status\":\"%s\"}", (NR>1?",":""), $1, $2, $3} END{print "]"}' "$d/vms" ;;
  inspect)
    [ -f "$d/sizes-$2" ] || exit 1
    read cpus mib < "$d/sizes-$2"
    printf '{"config":{"resources":{"cpus":%s,"memory_mib":%s},"network":{"secrets":{"secrets":[' "$cpus" "$mib"
    sep=
    cat "$d/secrets-$2" 2>/dev/null | { while read var hosts; do
      printf '%s{"env_var":"%s","allowed_hosts":[' "$sep" "$var"; sep=,
      hsep=; for h in $(echo "$hosts" | tr , ' '); do printf '%s{"exact":"%s"}' "$hsep" "$h"; hsep=,; done
      printf ']}'
    done; }
    echo ']}}}}' ;;
  stop) log "msb $all"; [ -f "$d/fail-stop" ] && exit 1; halt "$4" ;;
  start)
    if [ -f "$d/fail-start" ]; then echo "msb could not start the VM" >&2; exit 1; fi
    log "msb $all key=${MODEL_API_KEY:+set} tmp=$TMPDIR"; boot "$2" ;;
  remove)
    log "msb $all"; [ -f "$d/fail-remove" ] && exit 1
    [ -f "$d/fail-second-remove" ] && [ -s "$d/created" ] && exit 1
    awk -v n="$3" '$1!=n' "$d/vms" > "$d/vms.new" && mv "$d/vms.new" "$d/vms"
    rm -f "$d/sizes-$3" "$d/secrets-$3"
    [ -f "$d/remove-reports-failure" ] && [ ! -s "$d/created" ] && exit 1; exit 0 ;;
  create)
    log "msb $all"; [ -f "$d/fail-create" ] && exit 1
    shift 2; keys=; rm -f "$d/secrets.new"; : > "$d/secrets.new"
    while [ $# -gt 0 ]; do
      case "$1" in
        --name) name=$2 ;;
        --cpus) cpus=$2 ;;
        --memory) mib=$(( ${2%G} * 1024 )) ;;
        --secret) var=${2%%[:@]*}; echo "$var ${2#*@}" >> "$d/secrets.new"
                  eval "value=\${$var:-}"; [ -n "$value" ] && keys="$keys $var" ;;
      esac
      shift 2
    done
    n=$(( $(cat "$d/created" 2>/dev/null || echo 0) + 1 )); echo $n > "$d/created"
    echo "$name new-$n Running" >> "$d/vms"; echo "$cpus $mib" > "$d/sizes-$name"
    mv "$d/secrets.new" "$d/secrets-$name"
    rm -f "$d/gw-enabled" "$d/restored-workspace"; gateway inactive 0
    log "created with keys:$keys tmp=$TMPDIR" ;;
  modify)
    log "msb $all"; [ -f "$d/fail-modify" ] && exit 1
    name=$2; shift 2
    [ "$(status "$name")" = Stopped ] || { log "MODIFIED A VM THAT IS NOT STOPPED"; exit 1; }
    read cpus mib < "$d/sizes-$name"
    while [ $# -gt 0 ]; do
      case "$1" in
        --cpus) cpus=$2 ;;
        --memory) mib=$(( ${2%G} * 1024 )) ;;
        --secret) var=${2%%[:@]*}; grep -v "^$var " "$d/secrets-$name" > "$d/secrets.new"
                  echo "$var ${2#*@}" >> "$d/secrets.new"; mv "$d/secrets.new" "$d/secrets-$name" ;;
      esac
      shift 2
    done
    [ -f "$d/modify-forgets" ] || echo "$cpus $mib" > "$d/sizes-$name" ;;
  load)
    log "msb load"; cat "$3" > "$d/loaded"
    [ -f "$d/fail-load" ] && exit 1; exit 0 ;;
  exec)
    shift; tty=
    while :; do case "$1" in --workdir|--user) shift 2 ;; --tty) tty=1; shift ;; *) break ;; esac; done
    name=$1; shift 2
    if [ -n "$tty" ]; then log "msb $all"; [ ! -f "$d/fail-tty" ]; exit; fi
    if [ "$(status "$name")" != Running ]; then
      keys=
      while read -r var hosts; do
        eval "value=\${$var:-}"
        [ -n "$value" ] || { log "BOOT REFUSED $name: $1 $2"; exit 1; }
        keys="$keys $var=$value"
      done < "$d/secrets-$name"
      log "BOOTED $name:$keys: $1 $2"; boot "$name"; trap 'halt "$name"' EXIT
    fi
    case "$1 $2" in
      "systemctl show") [ -f "$d/fail-show" ] && exit 1; cat "$d/gw"; exit 0 ;;
      "systemctl enable") log "guest $*"; [ -f "$d/fail-gateway-start" ] && exit 1; : > "$d/gw-enabled"; gatewayup; exit 0 ;;
      "systemctl stop") log "guest $*"; [ -f "$d/fail-gateway-stop" ] && exit 1
                        [ -f "$d/gateway-survives" ] || gateway inactive 0; exit 0 ;;
      "cat --") log "msb stream out"; cat "$d/backup.zip"; [ -f "$d/tamper" ] && printf x; exit 0 ;;
      "sh -c") ;;
      *) log "guest $*"; exit 0 ;;
    esac
    script=$3
    case "$script" in
      *"-cpf -"*) log "msb workspace export"; [ -f "$d/fail-export" ] && exit 1
        if [ -f "$d/bigws" ]; then yes | head -c 200000; exit 0; fi
        echo TARDATA; exit 0 ;;
      *"-tf -"*) cat > /dev/null; log "msb workspace check"; exit 0 ;;
      *"-xpf -"*) cat > "$d/restored-workspace"; log "msb workspace restore"; exit 0 ;;
      *'cat > "$1"'*) cat > /dev/null; log "msb stream in"; exit 0 ;;
      *'dir=$(mktemp -d)'*) ;;
      *) exit 0 ;; # the question whether the VM's services are up
    esac
    # A guest job: sh -c SCRIPT sh PYTHON HERMES JOB ARGS...
    shift 6
    key=$1
    case "$1" in
      kit) key="kit-$2-$3" ;;
      slack|backup|update) key="$1-$2" ;;
      drain) [ "$2" = cancel ] && key=drain-cancel ;;
    esac
    if [ -f "$d/real-jobs" ]; then
      if [ -f "$d/answer-$key" ]; then cat > /dev/null; answer "$key"; fi
      # The job runs with a stand-in Hermes folder whose package manager names this host's python3.
      exec sh -c "$script" sh "$(command -v python3)" "$d/hermes" "$@"
    fi
    cat > "$d/sent-$key"
    log "job $*"
    # power-off-KEY: this job's VM powers itself off once the job has answered.
    if [ -f "$d/power-off-$key" ]; then rm "$d/power-off-$key"; trap 'halt "$name"' EXIT; fi
    answer "$key"
    if [ -f "$d/fail-$key" ]; then echo '{"status": "failed", "class": "planted_failure", "output": "x"}'; exit 1; fi
    case "$key" in
      drain-cancel) echo '{"running": true}' ;;
      drain)
        n=$(( $(cat "$d/drain-count" 2>/dev/null || echo 0) + 1 )); echo $n > "$d/drain-count"
        f="$d/drain-$n.json"; [ -f "$f" ] || f=$(ls "$d"/drain-*.json 2>/dev/null | sort -V | tail -1)
        if [ -z "$f" ]; then echo '{"running": true, "marker": true, "fresh": true, "state": "draining", "active": 0, "work": []}'; exit 0; fi
        cat "$f"; exit "$(cat "$f.exit" 2>/dev/null || echo 0)" ;;
      fresh)
        # Like the real job: a VM something was restored into is no longer fresh.
        if [ -f "$d/restored-workspace" ]; then echo '{"status": "failed", "class": "workspace_not_empty"}'; exit 1; fi
        echo '{"status": "passed"}' ;;
      backup-make)
        # The VM's own check refuses names the restore would not write exactly.
        [ -f "$d/external" ] && { echo '{"status": "failed", "class": "archive_external_path_not_allowed"}'; exit 1; }
        python3 -c 'import sys, zipfile; z = zipfile.ZipFile(sys.argv[1], "w"); z.writestr("state.db", "x"); z.close()' "$d/backup.zip"
        sum=$(sha256sum "$d/backup.zip" | cut -d" " -f1); size=$(stat -c %s "$d/backup.zip")
        echo "{\"status\": \"passed\", \"lock_existed\": false, \"commit\": \"0123456789abcdef0123456789abcdef01234567\", \"sha256\": \"$sum\", \"size\": $size}" ;;
      *) echo '{"status": "passed", "output": "fine"}' ;;
    esac ;;
  *) log "msb $all" ;;
esac
`

// fakeDocker is the host's docker CLI as build uses it. It records the build's kit image and
// seeds folder in build.
const fakeDocker = `#!/bin/sh
d=$(dirname "$0")/..
case "$1 $2" in
  "buildx build")
    # buildx build -f WORK/Dockerfile --build-context files=FOLDER (--output type=cacheonly | --load -t TAG) WORK
    mode=cacheonly; [ "$7" = --load ] && mode="load $9"
    echo "docker build $mode" >> "$d/calls"
    echo "$(grep '^FROM' "$4" | tail -1) $6" > "$d/build"
    [ -f "$d/fail-build" ] && { echo "planted build failure" >&2; exit 1; }
    exit 0 ;;
  save*) [ -f "$d/scratch" ] && ls -A "$(cat "$d/scratch")" > "$d/listed"; echo image; echo "docker save $2" >> "$d/calls"; [ -f "$d/fail-save" ] && exit 1; exit 0 ;;
  "image rm") echo "docker image rm $3" >> "$d/calls" ;;
  *) exit 2 ;;
esac
`

// plantedKey is what the fake systemd-creds decrypts every key to; it must never appear in a
// call's arguments, a log or the output.
const plantedKey = "sk-PLANTED-0123456789"

const fakeCreds = `#!/bin/sh
case " $* " in *" decrypt "*) echo "` + plantedKey + `" ;; esac
exit 0
`

// newMachine is a host where ada's VM runs under its unit with its gateway up, beside grace's
// stopped VM.
func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{t: t, dir: t.TempDir(), ctx: context.Background()}
	bin := filepath.Join(m.dir, "bin")
	for name, text := range map[string]string{"lib.sh": fakeLib, "msb": fakeMsb, "systemctl": fakeSystemctl, "sudo": fakeSudo,
		"docker": fakeDocker, "systemd-creds": fakeCreds} {
		m.write("bin/"+name, text)
		os.Chmod(filepath.Join(bin, name), 0o755)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TROUPE_MSB", filepath.Join(bin, "msb"))
	t.Setenv("HOME", filepath.Join(m.dir, "home"))
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("TROUPE_MSB_HOME", filepath.Join(m.dir, "msb-home"))
	m.vms("ada old Running", "grace g Stopped")
	m.write("sizes-ada", "2 4096\n")
	m.write("secrets-ada", "")
	m.write("sizes-grace", "2 4096\n")
	m.write("unit-hermes-vm@ada.service", "active\n")
	m.write("gw", "ActiveState=active\nMainPID=4242\nNRestarts=0\nExecMainStartTimestampMonotonic=4242\n")
	m.write("gw-enabled", "")
	m.write("vm-units", "Id=hermes-vm@ada.service\nMainPID=42\nActiveState=active\n")
	return m
}

func (m *machine) path(name string) string { return filepath.Join(m.dir, name) }

func (m *machine) write(name, text string) {
	m.t.Helper()
	os.MkdirAll(filepath.Dir(m.path(name)), 0o755)
	if err := os.WriteFile(m.path(name), []byte(text), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) remove(name string) { os.Remove(m.path(name)) }

func (m *machine) read(name string) string {
	data, _ := os.ReadFile(m.path(name))
	return string(data)
}

// interruptAt presses Ctrl+C the first time a call whose line contains text is logged, while
// that call runs.
func (m *machine) interruptAt(text string) {
	m.write("interrupt-at", text)
	ctx, cancel := context.WithCancel(context.Background())
	m.ctx = ctx
	dir := m.dir
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(dir, "interrupt-now")); err == nil {
				cancel()
				os.WriteFile(filepath.Join(dir, "interrupted"), nil, 0o644)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	m.t.Cleanup(cancel)
}

func (m *machine) uninterrupted() {
	m.ctx = context.Background()
	m.remove("interrupt-at")
}

// vms sets what msb lists: one "NAME ID Running|Stopped" per VM.
func (m *machine) vms(lines ...string) {
	m.t.Helper()
	text := ""
	for _, line := range lines {
		text += line + "\n"
	}
	m.write("vms", text)
}

// stopped makes ada's VM stopped with its unit down, as troupe stop leaves it.
func (m *machine) stopped() {
	m.t.Helper()
	m.vms("ada old Stopped", "grace g Stopped")
	m.write("unit-hermes-vm@ada.service", "inactive\n")
	m.write("gw", "ActiveState=inactive\nMainPID=0\nNRestarts=0\nExecMainStartTimestampMonotonic=0\n")
}

// vmProcess leaves a process on this machine that looks like ada's VM (msb machine --name
// ada), as one msb failed to stop would, until the test ends.
func (m *machine) vmProcess() {
	m.t.Helper()
	m.write("machine", "read line\n")
	cmd := &exec.Cmd{Path: "/bin/sh", Args: []string{"msb", "machine", "--name", "ada"}, Dir: m.dir}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() {
		stdin.Close()
		cmd.Wait()
	})
	if msb.Gone("ada") {
		m.t.Fatal("the stand-in VM process does not look like a VM process")
	}
}

// request is the request.json the last guest job of this key was sent.
func (m *machine) request(key string) string {
	m.t.Helper()
	file, err := os.Open(m.path("sent-" + key))
	if err != nil {
		m.t.Fatal(err)
	}
	defer file.Close()
	for reader := tar.NewReader(file); ; {
		header, err := reader.Next()
		if err != nil {
			m.t.Fatalf("the %s job was sent no request: %v", key, err)
		}
		if header.Name == "request.json" {
			data, _ := io.ReadAll(reader)
			return string(data)
		}
	}
}

func (m *machine) runner() msb.Runner {
	return msb.Runner{Binary: m.path("bin/msb"), Log: m.path("native.log")}
}

func (m *machine) calls() string { return m.read("calls") }

func (m *machine) has(call string) bool { return strings.Contains(m.calls(), call+"\n") }

// order fails unless each line appears in calls, in this order.
func (m *machine) order(lines ...string) {
	m.t.Helper()
	calls := m.calls()
	at := 0
	for _, line := range lines {
		i := strings.Index(calls[at:], line)
		if i < 0 {
			m.t.Fatalf("missing or out of order: %q\ncalls:\n%s", line, calls)
		}
		at += i + len(line)
	}
}

// testTiming is every wait shortened.
func testTiming() Timing {
	return Timing{ReadyTries: 3, ReadyEvery: time.Millisecond, StopWait: 50 * time.Millisecond, StopEvery: time.Millisecond,
		Keepalive: time.Hour, Boot: time.Millisecond, Drain: DrainTiming{Poll: time.Millisecond, Refresh: time.Hour, Note: time.Hour}}
}

// host is a machine and ada, for the commands that need no kit: start, stop and drain.
type host struct {
	*machine
	agent    *Agent
	out, err bytes.Buffer
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{machine: newMachine(t)}
	h.write("drain-1.json", idle)
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h.agent = &Agent{
		Name: "ada", Command: "test", Paths: guard.Paths{Pairs: h.path("pairs")}, Slack: true,
		Terminal: strings.NewReader(""),
		Printer:  &progress.Printer{Agent: "Ada", Out: &h.out, Err: &h.err, Now: func() time.Time { return clock }},
		Runner:   h.runner(),
		Timing:   testTiming(),
	}
	return h
}

const idle = `{"running": true, "marker": true, "fresh": true, "state": "draining", "active": 0, "work": []}`

func busy(n int, work string) string {
	return fmt.Sprintf(`{"running": true, "marker": true, "fresh": true, "state": "draining", "active": %d, "work": [%s]}`, n, work)
}

func (h *host) drains(answers ...string) {
	for i, answer := range answers {
		h.write(fmt.Sprintf("drain-%d.json", i+1), answer)
	}
}

func (h *host) lines() string { return h.out.String() + h.err.String() }

func failureClass(err error) string {
	var f Failure
	if errors.As(err, &f) {
		return f.Class
	}
	return ""
}

// --- stop ---------------------------------------------------------------------------

func TestStopDrainsThenStopsTheUnitThenTheVM(t *testing.T) {
	h := newHost(t)
	if err := h.agent.Stop(context.Background(), 60); err != nil {
		t.Fatalf("%v\n%s", err, h.lines())
	}
	h.order("sudo -v", "job drain engage", "systemctl disable --now hermes-vm@ada.service", "msb stop --timeout 100 ada")
	if h.has("job drain cancel") {
		t.Fatal("a successful stop cancelled its drain")
	}
	if !strings.Contains(h.out.String(), "Ada stop: ok in 0s. Stopped; boot will not start it.") {
		t.Fatalf("output:\n%s", h.lines())
	}
}

func TestFailedDrainLeavesTheAgentRunningUntouched(t *testing.T) {
	h := newHost(t)
	h.write("drain-1.json.exit", "1")
	err := h.agent.Stop(context.Background(), 60)
	if failureClass(err) != "drain_failed; the agent is still running" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(h.calls(), "systemctl disable") || strings.Contains(h.calls(), "msb stop") {
		t.Fatalf("stopped after a failed drain:\n%s", h.calls())
	}
	if !h.has("job drain cancel") {
		t.Fatal("the failed drain did not clear its marker")
	}
}

func TestFailedUnitStopCancelsTheDrain(t *testing.T) {
	h := newHost(t)
	h.write("fail-unit-disable", "")
	err := h.agent.Stop(context.Background(), 60)
	if failureClass(err) != "vm_unit_stop_failed" || !h.has("job drain cancel") {
		t.Fatalf("err %v calls:\n%s", err, h.calls())
	}
}

func TestInterruptBetweenDrainAndStopCancelsTheDrain(t *testing.T) {
	h := newHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	h.agent.afterDrain = cancel
	err := h.agent.Stop(ctx, 60)
	if !errors.Is(err, ErrInterrupted) || !h.has("job drain cancel") || strings.Contains(h.calls(), "systemctl disable") {
		t.Fatalf("err %v calls:\n%s", err, h.calls())
	}
}

func TestAlreadyStoppedAgentIsOnlyDisabled(t *testing.T) {
	h := newHost(t)
	h.stopped()
	if err := h.agent.Stop(context.Background(), 60); err != nil {
		t.Fatal(err)
	}
	if !h.has("systemctl disable hermes-vm@ada.service") || strings.Contains(h.calls(), "job ") || strings.Contains(h.calls(), "BOOTED") {
		t.Fatalf("calls:\n%s", h.calls())
	}
}

// msb stop fails on a VM its unit already shut down; the inventory is the proof.
func TestMsbStopErrorIsFineWhenTheVMProvesStopped(t *testing.T) {
	h := newHost(t)
	h.write("fail-stop", "")
	if err := h.agent.Stop(context.Background(), 60); err != nil || !h.has("msb stop --timeout 100 ada") {
		t.Fatalf("err %v calls:\n%s", err, h.calls())
	}
}

func TestVMThatNeverStopsFails(t *testing.T) {
	h := newHost(t)
	h.write("unit-stop-leaves-vm", "")
	h.write("fail-stop", "")
	err := h.agent.Stop(context.Background(), 60)
	if failureClass(err) != "vm_still_running" {
		t.Fatalf("err %v", err)
	}
}

// A VM msb lists as stopped is not stopped while its process is still on the host.
func TestALiveVMProcessKeepsTheVMRunning(t *testing.T) {
	h := newHost(t)
	h.vmProcess()
	if err := h.agent.Stop(context.Background(), 60); failureClass(err) != "vm_still_running" {
		t.Fatalf("err %v\n%s", err, h.calls())
	}
}

// The unit's own stop (its ExecStop) stops the gateway through the VM's systemd, clears a
// drain and shuts the VM down; a VM that is not running is left alone, never booted to stop it.
func TestVMStop(t *testing.T) {
	h := newHost(t)
	if err := h.agent.VMStop(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.calls())
	}
	h.order("guest systemctl stop hermes-gateway.service", "job stop-gateway", "msb stop --timeout 100 ada")
	h = newHost(t)
	h.stopped()
	if err := h.agent.VMStop(context.Background()); err != nil || h.calls() != "" {
		t.Fatalf("err %v calls:\n%s", err, h.calls())
	}
	h = newHost(t)
	h.write("fail-stop", "")
	if err := h.agent.VMStop(context.Background()); failureClass(err) != "vm_stop_failed" {
		t.Fatalf("err %v", err)
	}
	h = newHost(t)
	h.write("ls.json", "nope")
	if err := h.agent.VMStop(context.Background()); failureClass(err) != "inventory_unreadable" || h.calls() != "" {
		t.Fatalf("err %v calls:\n%s", err, h.calls())
	}
}

// The unit's start gives msb the keys in its environment only, with its temporary files in
// memory; a failure names msb's words and never a key.
func TestVMStartPassesTheKeysInTheEnvironmentOnly(t *testing.T) {
	h := newHost(t)
	h.stopped()
	if err := VMStart(context.Background(), h.agent.Runner, "ada", []string{"MODEL_API_KEY=" + plantedKey}); err != nil {
		t.Fatal(err)
	}
	if !h.has("msb start ada key=set tmp=/dev/shm") || strings.Contains(h.calls(), plantedKey) {
		t.Fatalf("calls:\n%s", h.calls())
	}
	h.write("fail-start", "")
	err := VMStart(context.Background(), h.agent.Runner, "ada", []string{"MODEL_API_KEY=" + plantedKey})
	if err == nil || !strings.Contains(err.Error(), "msb could not start the VM") || strings.Contains(err.Error(), plantedKey) {
		t.Fatalf("err %v", err)
	}
}

// --- start --------------------------------------------------------------------------

func TestStartEnablesTheUnitAndWaitsUntilReady(t *testing.T) {
	h := newHost(t)
	h.stopped()
	if err := h.agent.Start(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.lines())
	}
	h.order("systemctl start hermes-vm@ada.service", "systemctl enable hermes-vm@ada.service", "guest systemctl enable --now hermes-gateway.service", "job ready --platform slack")
	if strings.Contains(h.calls(), "BOOTED") {
		t.Fatalf("an exec booted the VM before its unit did:\n%s", h.calls())
	}
	for _, want := range []string{"Ada start: started. Waiting for the gateway and Slack.", "Ada start: ok in 0s. Running; boot will start it."} {
		if !strings.Contains(h.out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, h.lines())
		}
	}
}

func TestStartWithoutSlackDoesNotRequireIt(t *testing.T) {
	h := newHost(t)
	h.agent.Slack = false
	if err := h.agent.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.has("job ready") {
		t.Fatalf("calls:\n%s", h.calls())
	}
}

func TestStartReportsAGatewayThatNeverGetsReady(t *testing.T) {
	h := newHost(t)
	h.write("answer-ready", `{"status": "failed", "class": "platform_not_connected"}`)
	h.write("exit-ready", "1")
	if err := h.agent.Start(context.Background()); failureClass(err) != "gateway_not_ready" {
		t.Fatalf("err %v", err)
	}
	// A gateway whose service never gets active in the VM is never asked whether it is ready.
	h2 := newHost(t)
	h2.write("gateway-stays-down", "")
	if err := h2.agent.Start(context.Background()); failureClass(err) != "gateway_not_ready" || h2.has("job ready --platform slack") {
		t.Fatalf("inactive service: err %v calls:\n%s", err, h2.calls())
	}
}

func TestStartRefusesBeforeAnyChange(t *testing.T) {
	cases := map[string]struct {
		setup func(h *host)
		class string
	}{
		"missing VM":           {func(h *host) { h.vms("grace g Stopped") }, "vm_missing; create the agent first"},
		"unreadable inventory": {func(h *host) { h.write("ls.json", `nope`) }, "inventory_unreadable"},
		"an inventory of null": {func(h *host) { h.write("ls.json", `null`) }, "inventory_unreadable"},
		"sudo refused":         {func(h *host) { h.write("sudo-exit", "1") }, "sudo_required"},
	}
	for title, c := range cases {
		t.Run(title, func(t *testing.T) {
			h := newHost(t)
			c.setup(h)
			err := h.agent.Start(context.Background())
			if failureClass(err) != c.class {
				t.Fatalf("err %v", err)
			}
			if strings.Contains(h.calls(), "systemctl enable") {
				t.Fatalf("changed the unit:\n%s", h.calls())
			}
		})
	}
}

func TestStartReportsAUnitThatDoesNotStart(t *testing.T) {
	h := newHost(t)
	h.stopped()
	h.write("fail-unit-start", "")
	if err := h.agent.Start(context.Background()); failureClass(err) != "vm_unit_start_failed" || strings.Contains(h.calls(), "guest") {
		t.Fatalf("err %v calls:\n%s", err, h.calls())
	}
}

// Passwordless sudo is enough: sudo -v, which sudo-rs answers with a password prompt even under
// NOPASSWD, is never run.
func TestPasswordlessSudoIsNeverVerified(t *testing.T) {
	h := newHost(t)
	h.write("sudo-nopasswd", "")
	h.write("sudo-exit", "1")
	if err := h.agent.Stop(context.Background(), 60); err != nil {
		t.Fatalf("%v\n%s", err, h.lines())
	}
	if h.has("sudo -v") {
		t.Fatalf("verified a passwordless sudo:\n%s", h.calls())
	}
}

func TestLocksAreSharedWithOtherTools(t *testing.T) {
	h := newHost(t)
	held, err := guard.Acquire(h.agent.Paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.agent.Start(context.Background()); failureClass(err) != "pair_maintenance_busy" {
		t.Fatalf("host lock: %v", err)
	}
	held.Release()
	home, _ := os.UserHomeDir()
	own, err := guard.AcquireFile(filepath.Join(home, ".local/state/sandbox-replacements/ada/maintenance.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer own.Release()
	if err := h.agent.Start(context.Background()); failureClass(err) != "maintenance_already_running" {
		t.Fatalf("agent lock: %v", err)
	}
}

// --- drain --------------------------------------------------------------------------

func TestDrainWaitsUntilNothingRunsAndKeepsTheMarker(t *testing.T) {
	h := newHost(t)
	h.drains(busy(2, `"cron 3m", "chat"`), busy(1, `"cron 4m"`), idle)
	if err := h.agent.Drain(context.Background(), 60); err != nil {
		t.Fatalf("%v\n%s", err, h.lines())
	}
	if h.has("job drain cancel") {
		t.Fatal("a finished drain cleared its marker")
	}
	out := h.out.String()
	for _, want := range []string{
		"Ada drain: started. Refusing new work and waiting for current work to finish (up to 60 minutes).",
		"Ada drain: waiting. 2 unit(s) still running (cron 3m, chat), 60 minutes left.",
		"Ada drain: waiting. 1 unit(s) still running, 60 minutes left.",
		"Ada drain: ok in 0s. Nothing is running. The gateway stays drained until it is stopped.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// An idle gateway whose first status predates the marker is proven within the quick polls,
// never after a full Poll.
func TestDrainPollsQuicklyUntilTheStatusIsFresh(t *testing.T) {
	h := newHost(t)
	h.agent.Timing.Drain = DrainTiming{Poll: time.Hour, Refresh: time.Hour, Note: time.Hour, First: time.Millisecond, FirstTries: 3}
	h.drains(`{"running": true, "marker": true, "fresh": false, "state": "draining", "active": 0}`, idle)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.agent.Drain(ctx, 60); err != nil {
		t.Fatalf("waited a full poll for an idle gateway: %v\n%s", err, h.lines())
	}
}

func TestDrainNeverCountsAStaleOrUnreadableStatus(t *testing.T) {
	cases := map[string]string{
		"older than the marker": `{"running": true, "marker": true, "fresh": false, "state": "draining", "active": 0}`,
		"not yet draining":      `{"running": true, "marker": true, "fresh": true, "state": "running", "active": 0}`,
		"fractional count":      `{"running": true, "marker": true, "fresh": true, "state": "draining", "active": 0.5}`,
		"negative count":        `{"running": true, "marker": true, "fresh": true, "state": "draining", "active": -1}`,
		"running unknown":       `{"marker": true, "fresh": true, "state": "draining", "active": 0}`,
	}
	for title, status := range cases {
		t.Run(title, func(t *testing.T) {
			h := newHost(t)
			h.drains(status)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if err := h.agent.Drain(ctx, 60); err == nil {
				t.Fatal("drained on a status that proves nothing")
			}
			if !h.has("job drain cancel") {
				t.Fatal("the marker was left behind")
			}
		})
	}
}

func TestDrainFailures(t *testing.T) {
	cases := map[string]struct {
		setup   func(h *host)
		message string
	}{
		"cap reached":       {func(h *host) { h.drains(busy(1, `"cron 61m"`)) }, "Work is still running after 1 minutes. The gateway resumed accepting work."},
		"status unreadable": {func(h *host) { h.drains(busy(1, ""), "garbage") }, "The gateway status was unreadable."},
		"gateway stopped while draining": {func(h *host) {
			h.drains(busy(1, ""), `{"running": false}`)
		}, "The gateway stopped while draining."},
		"first call failed": {func(h *host) { h.write("drain-1.json.exit", "1") }, "Could not write the drain marker."},
		"later call failed": {func(h *host) {
			h.drains(busy(1, ""), busy(1, ""))
			h.write("drain-2.json.exit", "1")
		}, "Could not read the gateway status."},
	}
	for title, c := range cases {
		t.Run(title, func(t *testing.T) {
			h := newHost(t)
			c.setup(h)
			var err error
			if title == "cap reached" {
				err = drainWithElapsedCap(h)
			} else {
				err = h.agent.Drain(context.Background(), 60)
			}
			if !errors.Is(err, ErrDrainFailed) {
				t.Fatalf("err %v", err)
			}
			if !strings.Contains(h.err.String(), c.message) {
				t.Fatalf("stderr %q, want %q", h.err.String(), c.message)
			}
			if !h.has("job drain cancel") {
				t.Fatal("the marker was left behind")
			}
		})
	}
}

// drainWithElapsedCap runs a one-minute drain whose clock has already run out.
func drainWithElapsedCap(h *host) error {
	old := since
	since = func(t time.Time) time.Duration { return time.Hour }
	defer func() { since = old }()
	return h.agent.Drain(context.Background(), 1)
}

func TestAgentWrittenStatusCannotReachTheTerminalRaw(t *testing.T) {
	h := newHost(t)
	h.drains(busy(2, `"cron 3m", "\u001b[2Jx", "rm -rf /", "verylongkindofworkname"`), idle)
	if err := h.agent.Drain(context.Background(), 60); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.out.String(), "2 unit(s) still running (cron 3m), 60 minutes left.") || strings.Contains(h.lines(), "\x1b") {
		t.Fatalf("output:\n%q", h.lines())
	}
}

func TestLongDrainRefreshesTheMarker(t *testing.T) {
	h := newHost(t)
	h.agent.Timing.Drain.Refresh = 0
	h.drains(busy(1, ""), busy(1, ""), idle)
	if err := h.agent.Drain(context.Background(), 60); err != nil {
		t.Fatal(err)
	}
	if strings.Count(h.calls(), "job drain engage") != 3 || strings.Contains(h.calls(), "job drain status") {
		t.Fatalf("calls:\n%s", h.calls())
	}
}

func TestDrainNeverBootsAStoppedVM(t *testing.T) {
	h := newHost(t)
	h.stopped()
	if err := h.agent.Drain(context.Background(), 60); err != nil {
		t.Fatal(err)
	}
	if h.calls() != "" || !strings.Contains(h.out.String(), "drain: skipped. The VM is not running") {
		t.Fatalf("calls:\n%s\noutput:\n%s", h.calls(), h.lines())
	}
}

func TestStoppedGatewayClearsTheMarkerItJustWrote(t *testing.T) {
	h := newHost(t)
	h.drains(`{"running": false}`)
	if err := h.agent.Drain(context.Background(), 60); err != nil {
		t.Fatal(err)
	}
	if !h.has("job drain cancel") || !strings.Contains(h.out.String(), "drain: skipped. The gateway is not running") {
		t.Fatalf("calls:\n%s", h.calls())
	}
}

func TestInterruptedDrainClearsTheMarker(t *testing.T) {
	h := newHost(t)
	h.agent.Timing.Drain.Poll = time.Hour
	h.drains(busy(1, ""))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := h.agent.Drain(ctx, 60); !errors.Is(err, ErrInterrupted) || !h.has("job drain cancel") {
		t.Fatalf("err %v calls:\n%s", err, h.calls())
	}
}

func TestCancelOnlyClears(t *testing.T) {
	h := newHost(t)
	if err := h.agent.CancelDrain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h.calls(), "job drain engage") || !h.has("job drain cancel") {
		t.Fatalf("calls:\n%s", h.calls())
	}
}

// A drain cannot tell whether the VM runs without the inventory: it fails and execs nothing.
func TestDrainNeedsAReadableInventory(t *testing.T) {
	h := newHost(t)
	h.write("ls.json", "nope")
	if err := h.agent.Drain(context.Background(), 60); !errors.Is(err, ErrDrainFailed) || h.calls() != "" {
		t.Fatalf("err %v calls:\n%s", err, h.calls())
	}
}
