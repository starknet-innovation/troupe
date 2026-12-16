package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/starknet-innovation/troupe/internal/config"
	"github.com/starknet-innovation/troupe/internal/guard"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/published"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/secret"
)

// liveSystemctl stands in for systemd on the one unit troupe has, hermes-vm@NAME.service: a
// start and a stop run what the unit's ExecStart and ExecStop run, the troupe binary built
// beside it. The live test cannot use the real unit: installing and driving it needs sudo.
const liveSystemctl = `#!/bin/sh
d=$(dirname "$0")
verb=$1; shift
now=""
[ "${1:-}" = --now ] && { now=1; shift; }
name=${1#hermes-vm@}; name=${name%.service}
start() { [ -f "$d/active-$name" ] || { "$d/troupe" vm start "$name" && touch "$d/active-$name"; }; }
stop() { "$d/troupe" vm stop "$name"; code=$?; rm -f "$d/active-$name"; return $code; }
case "$verb" in
  is-active) if [ -f "$d/active-$name" ]; then echo active; else echo inactive; exit 3; fi ;;
  start) start ;;
  stop) stop ;;
  enable) touch "$d/enabled-$name"; [ -z "$now" ] || start ;;
  disable) rm -f "$d/enabled-$name"; [ -z "$now" ] || stop ;;
esac
`

// liveSudo runs what it is given: the test's systemctl needs no privilege.
const liveSudo = `#!/bin/sh
[ "$1" = -n ] && shift
case "$1" in -v | true) exit 0 ;; esac
exec "$@"
`

// TestLive takes one real throwaway agent through its whole life on microsandbox, with the
// commands' own code: create, restart, a rotated key and an added service (secret set), resize,
// reset (interrupted once while its VM is created), rebuild (interrupted once after the old VM is
// gone, and stopped before its model turn) and delete. It runs only when asked:
//
//	TROUPE_MSB_LIVE=REGISTRY/TYPE:VERSION  the kit's image, in this machine's Docker
//	TROUPE_MSB_HOME=DIR                    a scratch microsandbox home (required: never troupe's own)
//	TROUPE_MSB_LIVE_SOURCE=DIR             optional: the kit's source folder, for an image that
//	                                       carries no troupe label yet (one built here, not
//	                                       pushed): the test labels a copy of it, as kit push does
//
// Everything it writes is under TROUPE_MSB_HOME: the home folder it runs with (troupe's data,
// state and keys), and microsandbox's own state. The keys are random strings made here, kept
// as plain files there: no real key is read, and none is printed. It spends no inference: no
// message is sent to the agent, and its gateway has no messaging platform to receive one.
// systemd is replaced by a script that runs the unit's own commands (liveSystemctl).
func TestLive(t *testing.T) {
	reference, scratch := os.Getenv("TROUPE_MSB_LIVE"), os.Getenv("TROUPE_MSB_HOME")
	if reference == "" {
		t.Skip("set TROUPE_MSB_LIVE to run against a real microsandbox")
	}
	if !filepath.IsAbs(scratch) || scratch == filepath.Dir(scratch) {
		t.Fatal("TROUPE_MSB_HOME must name a scratch folder")
	}
	const name, display = "troupe-live-lab", "Troupe Live Lab"
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()

	// The host: troupe's unit commands, a systemctl that runs them, and a home of its own.
	bin := filepath.Join(scratch, "bin")
	home := filepath.Join(scratch, "home")
	for _, dir := range []string{bin, home} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.Command("go", "build", "-tags", "dev", "-o", filepath.Join(bin, "troupe"), "./cmd/troupe")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building troupe: %v\n%s", err, out)
	}
	for file, text := range map[string]string{"systemctl": liveSystemctl, "sudo": liveSudo} {
		if err := os.WriteFile(filepath.Join(bin, file), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(filepath.Join(bin, "msb"))
	if err := os.Symlink(msb.Program(), filepath.Join(bin, "msb")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	log := filepath.Join(scratch, "live.log")
	var lines strings.Builder
	a := &Agent{Name: name, Command: "live", Paths: guard.Default(), Terminal: strings.NewReader(""), Timing: DefaultTiming(),
		Printer: &progress.Printer{Agent: display, Out: &lines, Err: &lines, Now: time.Now},
		Runner:  msb.Runner{Log: log}}
	fail := func(what string, err error) {
		t.Helper()
		data, _ := os.ReadFile(a.Runner.Log)
		if len(data) > 4000 {
			data = data[len(data)-4000:]
		}
		t.Fatalf("%s: %v\n--- troupe's lines\n%s--- log tail (%s)\n%s", what, err, lines.String(), a.Runner.Log, data)
	}
	reg := registry.Registry{Data: config.DataDir()}
	folder := filepath.Join(reg.Data, "agents", name)
	docker := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	// Whatever an earlier run left, and whatever this one leaves when it fails.
	labelled := ""
	clean := func() {
		quiet := *a
		quiet.Printer = &progress.Printer{Agent: display, Out: &strings.Builder{}, Err: &strings.Builder{}, Now: time.Now}
		quiet.Delete(context.Background(), folder)
		os.RemoveAll(filepath.Join(reg.Data, "kits"))
		if labelled != "" {
			docker("image", "rm", labelled)
		}
	}
	clean()
	defer clean()

	// The kit: an image built here carries no troupe label until it is pushed, so a copy gets
	// the label its source folder gives, exactly as troupe kit label prints it.
	if label, _ := docker("image", "inspect", reference, "--format", `{{index .Config.Labels "`+published.LabelName+`"}}`); label == "" {
		source := os.Getenv("TROUPE_MSB_LIVE_SOURCE")
		if source == "" {
			t.Fatalf("%s has no %s label: set TROUPE_MSB_LIVE_SOURCE to the kit's source folder", reference, published.LabelName)
		}
		kit, err := published.ReadSource(source)
		if err != nil {
			t.Fatal(err)
		}
		value, err := kit.Encode()
		if err != nil {
			t.Fatal(err)
		}
		labelled = "troupe-live.local/" + reference[strings.LastIndex(reference, "/")+1:]
		build := exec.CommandContext(ctx, "docker", "build", "--label", published.LabelName+"="+value, "-t", labelled, "-")
		build.Stdin = strings.NewReader("FROM " + reference + "\n")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("labelling %s: %v\n%s", reference, err, out)
		}
		reference = labelled
	}
	typ, version, _ := strings.Cut(reference[strings.LastIndex(reference, "/")+1:], ":")
	hermes, err := docker("image", "inspect", reference, "--format", `{{index .Config.Labels "org.host.hermes.version"}}`)
	if err != nil {
		t.Fatalf("%s: %v", reference, err)
	}
	logFile, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	img := published.Image{Reference: reference, Type: typ, Version: version, Hermes: hermes}
	base, err := published.Docker{Log: msb.LogWriter(logFile)}.Extract(ctx, reg.Data, img)
	if err != nil {
		fail("reading the kit", err)
	}

	// The keys: one random string per required service that is not Slack's, as plain files.
	declared, err := secret.KitServices(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(secret.DefaultRoot(), name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := secret.SetTier(secret.DefaultRoot(), name, secret.File); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{} // by variable; compared, never printed
	setKey := func(svc secret.Service) {
		t.Helper()
		raw := make([]byte, 24)
		rand.Read(raw)
		value := "live-" + hex.EncodeToString(raw)
		store := &secret.Store{Agent: name, Services: []secret.Service{svc}, Root: secret.DefaultRoot(),
			ReadSecret: func(string) ([]byte, error) { return []byte(value), nil }}
		if err := store.Set(ctx, svc.Name); err != nil {
			t.Fatalf("storing a key for %s: %v", svc.Name, err)
		}
		values[svc.Env] = value
	}
	var services []string
	for _, s := range declared {
		if s.Required && !s.Slack {
			setKey(s.Service())
			services = append(services, s.Name)
		}
	}
	if len(services) == 0 {
		t.Fatalf("%s requires no key: the test needs one service to rotate", reference)
	}
	env, _ := os.ReadFile(filepath.Join(base, "env"))
	sizes := published.Defaults{CPUs: 2, MemoryGiB: 4, RootGiB: 20, DockerGiB: 5}
	if _, err := published.Write(reg.Data, published.Agent{Name: name, DisplayName: display, Image: img, Sizes: sizes,
		Services: services, Env: env, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	options := func() RecreateOptions {
		t.Helper()
		kit, err := ReadKit(reg, name)
		if err != nil {
			t.Fatal(err)
		}
		list, err := reg.Services(name)
		if err != nil {
			t.Fatal(err)
		}
		return RecreateOptions{Kit: kit, Units: func() error { return nil },
			Secrets: &secret.Store{Agent: name, Services: list, Root: secret.DefaultRoot()}}
	}
	guestOut := func(script string) string {
		t.Helper()
		out, err := a.Runner.Exec(ctx, msb.Guest{Name: name, Command: []string{"sh", "-c", script}}, msb.Call{Timeout: 2 * time.Minute})
		if err != nil {
			fail("guest: "+script, err)
		}
		return string(out)
	}
	vm := func() msb.Record {
		t.Helper()
		records, err := a.Runner.Inventory(ctx)
		if err != nil {
			fail("inventory", err)
		}
		return records[name]
	}
	// placeholders: every declared variable holds msb's placeholder in the VM, and no key the
	// test stored is anywhere in the VM's environment or the agent's .env.
	placeholders := func(when string) {
		t.Helper()
		seen := guestOut(`env; echo; cat /home/agent/.hermes/.env; systemctl show -p Environment ` + GuestGateway)
		for variable, value := range values {
			if strings.Contains(seen, value) {
				t.Fatalf("%s: a key is inside the VM", when)
			}
			if !strings.Contains(seen, variable+"=$MSB_"+variable+"\n") {
				t.Fatalf("%s: %s does not hold its placeholder in the VM", when, variable)
			}
		}
		list, _ := reg.Services(name)
		for service, problem := range SecretProblems(vm(), list) {
			if problem != "" {
				t.Fatalf("%s: secret %s: %s", when, service, problem)
			}
		}
	}
	running := func(when string) gatewayUnit {
		t.Helper()
		g, err := a.gateway(ctx)
		if err != nil || !g.Active || unitState(name) != "active" || vm().Status != "running" {
			fail(when+": the VM, its unit or its gateway is not up", err)
		}
		return g
	}

	// --- create
	if err := a.Recreate(ctx, func() RecreateOptions { o := options(); o.Create = true; return o }()); err != nil {
		fail("create", err)
	}
	// A creation logs beside its receipts; every later command has a log of its own.
	a.Runner.Log = log
	first := vm()
	if first.CPUs != sizes.CPUs || first.MemoryMiB != sizes.MemoryGiB<<10 {
		t.Fatalf("after create: %+v", first)
	}
	created := running("after create")
	placeholders("after create")
	state := filepath.Dir(LogFile(name, "x"))
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(scratch), ".scratch-*")); len(left) > 0 {
		t.Fatalf("an image archive was left: %v", left)
	}
	if _, err := docker("image", "inspect", image(name)); err == nil {
		t.Fatal("Docker still holds the agent's VM image, which has its seeds")
	}
	// The gateway, in its own environment, trusts the host its key is for: msb answers for
	// that host with its own certificate authority. Only a TLS handshake: no request.
	host := ""
	for _, s := range declared {
		if s.Name == services[0] {
			host = s.Hosts[0]
		}
	}
	if _, err := a.guestRoot(ctx, time.Minute, "sh", "-c", `set -eu
pid=$(systemctl show -p MainPID --value `+GuestGateway+`)
bundle=$(tr '\0' '\n' </proc/"$pid"/environ | sed -n 's/^SSL_CERT_FILE=//p')
[ -n "$bundle" ]
env -i SSL_CERT_FILE="$bundle" /usr/bin/python3 -I -c '
import socket, ssl, sys
with socket.create_connection((sys.argv[1], 443), timeout=20) as raw:
    ssl.create_default_context().wrap_socket(raw, server_hostname=sys.argv[1]).close()' `+host); err != nil {
		fail("the gateway's trust of "+host, err)
	}

	// --- restart: the gateway restarts in the VM; the VM and its unit stay.
	if err := a.Restart(ctx); err != nil {
		fail("restart", err)
	}
	restarted := running("after restart")
	if restarted.signature() == created.signature() || vm().ID != first.ID {
		t.Fatalf("after restart: the gateway did not change, or the VM did")
	}

	// --- secret set, a rotated key: the VM is started again, by its unit, in the same VM.
	rootOut := func(script string) string {
		t.Helper()
		out, err := a.guestRoot(ctx, 2*time.Minute, "sh", "-c", script)
		if err != nil {
			fail("guest, as root: "+script, err)
		}
		return string(out)
	}
	rootOut(`mountpoint -q /var/lib/docker && echo kept > /home/agent/workspace/live-root && echo kept > /var/lib/docker/live-docker && sync`)
	list, _ := reg.Services(name)
	old := values[list[0].Env]
	setKey(list[0])
	if err := a.Rekey(ctx, list[0]); err != nil {
		fail("secret set (rotation)", err)
	}
	rotated := running("after a rotation")
	if rotated.signature() == restarted.signature() || vm().ID != first.ID || values[list[0].Env] == old {
		t.Fatalf("after a rotation: the VM was not started again, or is another VM")
	}
	placeholders("after a rotation")

	// --- secret set, a service the VM does not have yet: declared in place, in the same VM.
	extra := secret.KitService{Name: "live-extra", Prompt: "Live test key", Env: "LIVE_EXTRA_KEY", Hosts: []string{"api.github.com", "github.com"}}
	kitServices, _ := json.Marshal(map[string]any{"services": append(declared, extra)})
	if err := os.WriteFile(filepath.Join(base, secret.ServicesFile), kitServices, 0o644); err != nil {
		t.Fatal(err)
	}
	setKey(extra.Service())
	if _, err := published.Change(folder, func(rec *registry.Record) { rec.Services = append(rec.Services, extra.Name) }); err != nil {
		t.Fatal(err)
	}
	if err := a.Rekey(ctx, extra.Service()); err != nil {
		fail("secret set (a new service)", err)
	}
	running("after a new service")
	placeholders("after a new service")
	if vm().ID != first.ID || len(vm().Secrets) != len(services)+1 {
		t.Fatalf("after a new service: %d secrets declared, or another VM", len(vm().Secrets))
	}
	// One service's placeholder may reach another's host, as it is: an agent that read one in its
	// own files sends it to its model with the rest of the conversation.
	if got := rootOut(`curl -sS -m 30 -o /dev/null -w '%{http_code}' -H 'X-Text: $MSB_` + list[0].Env + `' https://api.github.com/zen`); got != "200" {
		t.Fatalf("a placeholder sent to another service's host: %q", got)
	}

	// --- resize, in place: both disks keep what they hold.
	from := Sizes{CPUs: sizes.CPUs, MemoryGiB: sizes.MemoryGiB, RootGiB: sizes.RootGiB, DockerGiB: sizes.DockerGiB}
	to := Sizes{CPUs: 3, MemoryGiB: 5, RootGiB: 22, DockerGiB: sizes.DockerGiB}
	recorded := false
	if err := a.Resize(ctx, from, to, func() error {
		recorded = true
		_, err := published.Change(folder, func(rec *registry.Record) { rec.CPUs, rec.MemoryGiB, rec.RootGiB = to.CPUs, to.MemoryGiB, to.RootGiB })
		return err
	}); err != nil {
		fail("resize", err)
	}
	running("after resize")
	if resized := vm(); !recorded || resized.ID != first.ID || resized.CPUs != 3 || resized.MemoryMiB != 5<<10 {
		t.Fatalf("after resize: %+v recorded=%v", resized, recorded)
	}
	if got := rootOut(`nproc; cat /home/agent/workspace/live-root /var/lib/docker/live-docker; df -BG --output=size / | tail -1`); !strings.HasPrefix(got, "3\nkept\nkept\n") {
		t.Fatalf("after resize, CPUs and what both disks held: %q", got)
	}
	placeholders("after resize")

	// --- a stopped VM is never booted by a question, whatever the operator's shell exports.
	t.Setenv(list[0].Env, "the-operators-own")
	if err := a.Stop(ctx, 5); err != nil {
		fail("stop", err)
	}
	if _, err := a.guestRoot(ctx, time.Minute, "true"); err != msb.ErrNotRunning || vm().Status != "stopped" {
		t.Fatalf("an exec into the stopped VM: %v, then %s", err, vm().Status)
	}
	if err := a.Start(ctx); err != nil {
		fail("start", err)
	}
	running("after stop and start")
	placeholders("after stop and start")

	// interrupted runs a transaction and presses Ctrl+C when troupe prints a line with this text.
	interrupted := func(at string, run func(context.Context) error) {
		t.Helper()
		pressed, press := context.WithCancel(ctx)
		defer press()
		out := a.Printer.Out
		a.Printer.Out = pressOn{out, at, press}
		defer func() { a.Printer.Out = out }()
		if err := run(pressed); err != ErrInterrupted {
			fail("interrupted at "+at, err)
		}
	}

	// --- reset: a new VM from the kit, with the agent's keys and sizes, and nothing from before.
	// First cut off while msb creates the VM: nothing of it is left, and the next run goes on.
	creating := filepath.Join(a.stateRoot(), name, "reseed", "current", "creating.json")
	cut, press := context.WithCancel(ctx)
	go func() {
		for cut.Err() == nil {
			if _, err := os.Stat(creating); err == nil {
				time.Sleep(300 * time.Millisecond)
				press()
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	err = a.Recreate(cut, options())
	press()
	if err != ErrInterrupted || vm().ID != "" || !msb.Gone(name) {
		fail(fmt.Sprintf("a reset cut off in its creation left %+v", vm()), err)
	}
	if err := a.Recreate(ctx, options()); err != nil {
		fail("reset", err)
	}
	// A transaction logs beside its receipts, now filed: every later command has a log of its own.
	a.Runner.Log = log
	running("after reset")
	if fresh := vm(); fresh.ID == first.ID || fresh.CPUs != 3 || fresh.MemoryMiB != 5<<10 {
		t.Fatalf("after reset: %+v", fresh)
	}
	if got := rootOut(`ls /home/agent/workspace/live-root /var/lib/docker/live-docker 2>/dev/null | wc -l`); strings.TrimSpace(got) != "0" {
		t.Fatalf("after reset, the old VM's files are still there: %q", got)
	}
	placeholders("after reset")

	// --- rebuild: the state and the workspace in a new VM, with its Docker disk empty. First cut
	// off once the old VM is gone, so the backup is all there is; then stopped before its check,
	// which would send a model turn.
	rootOut(`echo kept > /home/agent/workspace/live-root && echo kept > /home/agent/.hermes/memories/live-state && echo gone > /var/lib/docker/live-docker && chown -R agent:agent /home/agent/workspace /home/agent/.hermes/memories && sync`)
	before := vm()
	a.Command = "rebuild"
	interrupted("creation: started", func(ctx context.Context) error { return a.Migrate(ctx, options()) })
	if vm().ID != "" {
		t.Fatal("the rebuild was not cut off between the removal and the creation")
	}
	a.Runner.Log = log
	interrupted("check: started", func(ctx context.Context) error { return a.Migrate(ctx, options()) })
	a.Runner.Log = log
	running("after rebuild")
	if moved := vm(); moved.ID == before.ID || moved.CPUs != 3 {
		t.Fatalf("after rebuild: %+v", moved)
	}
	if got := rootOut(`cat /home/agent/workspace/live-root /home/agent/.hermes/memories/live-state; ls /var/lib/docker/live-docker 2>/dev/null | wc -l`); got != "kept\nkept\n0\n" {
		t.Fatalf("after rebuild, what was kept: %q", got)
	}
	placeholders("after rebuild")

	// --- delete: nothing of the agent is left.
	if err := a.Delete(ctx, folder); err != nil {
		fail("delete", err)
	}
	if _, exists := func() (msb.Record, bool) {
		r, err := a.Runner.Inventory(ctx)
		return r[name], err != nil || r[name].ID != ""
	}(); exists || !msb.Gone(name) {
		t.Fatal("after delete: the VM is still there")
	}
	images, err := a.Runner.Output(ctx, msb.Call{Args: []string{"image", "ls"}, Private: true})
	if err != nil || strings.Contains(string(images), name) {
		t.Fatalf("after delete: microsandbox still holds the agent's image (%v)", err)
	}
	for _, path := range []string{folder, filepath.Join(secret.DefaultRoot(), name), state, filepath.Join(a.stateRoot(), name)} {
		if _, err := os.Lstat(path); err == nil {
			t.Fatalf("after delete: %s is left", path)
		}
	}
	if unitState(name) == "active" {
		t.Fatal("after delete: the unit is still active")
	}
	t.Log(fmt.Sprintf("troupe's lines:\n%s", lines.String()))
}

// pressOn passes lines on and calls press when one contains at.
type pressOn struct {
	out   io.Writer
	at    string
	press func()
}

func (p pressOn) Write(line []byte) (int, error) {
	if strings.Contains(string(line), p.at) {
		p.press()
	}
	return p.out.Write(line)
}
