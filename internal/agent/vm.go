package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
)

// UnitPrefix names an agent's host unit, which owns its VM's process; GuestGateway is the
// gateway's unit in the VM, which the kit's image carries.
const (
	UnitPrefix   = "hermes-vm@"
	GuestGateway = "hermes-gateway.service"
)

// Unit is the agent's host unit.
func (a *Agent) Unit() string { return UnitPrefix + a.Name + ".service" }

func unitState(name string) string {
	return answer("systemctl", "is-active", UnitPrefix+name+".service")
}

// Unit is what systemd says of an agent's host unit, read without sudo: its ActiveState (active,
// activating, inactive, failed), its SubState (auto-restart while systemd waits to start a unit
// that keeps failing) and whether it starts at boot. All empty when systemd does not answer.
type Unit struct {
	Active, Sub string
	AtBoot      bool
}

// UnitStatus asks systemd about an agent's host unit.
func UnitStatus(name string) Unit {
	var u Unit
	out := answer("systemctl", "show", "-p", "ActiveState", "-p", "SubState", "-p", "UnitFileState", UnitPrefix+name+".service")
	for _, line := range strings.Split(out, "\n") {
		switch key, value, _ := strings.Cut(strings.TrimSpace(line), "="); key {
		case "ActiveState":
			u.Active = value
		case "SubState":
			u.Sub = value
		case "UnitFileState":
			u.AtBoot = value == "enabled"
		}
	}
	return u
}

// UnitUp reports whether an agent's host unit is up (active, activating or reloading): with
// Restart=always it boots the agent's VM again within seconds even while that VM is stopped.
func UnitUp(name string) bool {
	state := unitState(name)
	return state == "active" || state == "activating" || state == "reloading"
}

// vmStopped: the VM is absent or stopped, and no VM process is left. No guest exec.
func (a *Agent) vmStopped(ctx context.Context) bool {
	records, err := a.Runner.Inventory(ctx)
	if err != nil {
		return false
	}
	record, exists := records[a.Name]
	return (!exists || record.Status == "stopped") && msb.Gone(a.Name)
}

// guestRoot runs a command in the VM as root, for its own systemd, and returns what it printed.
func (a *Agent) guestRoot(ctx context.Context, timeout time.Duration, command ...string) ([]byte, error) {
	return a.Runner.Exec(ctx, msb.Guest{Name: a.Name, User: "root", Command: command}, msb.Call{Timeout: timeout})
}

// up reports an agent the operator means to run: its unit is up, or its VM runs outside it.
func (a *Agent) up(ctx context.Context) bool { return UnitUp(a.Name) || !a.vmStopped(ctx) }

// gatewayUnit is what the VM's systemd says of the gateway's service.
type gatewayUnit struct {
	Active bool
	// PID is the service's main process, "0" when it has none; Restarts, how often systemd
	// restarted it since the VM booted; started, when its main process was started.
	PID, Restarts, started string
}

// signature changes whenever the gateway's process is another one.
func (g gatewayUnit) signature() string { return g.PID + " " + g.started }

// gateway asks the VM's systemd about the gateway's service: the only evidence of the gateway
// troupe takes. A VM that is not running runs no gateway.
func (a *Agent) gateway(ctx context.Context) (gatewayUnit, error) {
	out, err := a.guestRoot(ctx, 30*time.Second, "systemctl", "show", GuestGateway,
		"-p", "ActiveState", "-p", "MainPID", "-p", "NRestarts", "-p", "ExecMainStartTimestampMonotonic")
	if errors.Is(err, msb.ErrNotRunning) {
		return gatewayUnit{PID: "0"}, nil
	}
	if err != nil {
		return gatewayUnit{}, err
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			values[key] = value
		}
	}
	if values["ActiveState"] == "" || values["MainPID"] == "" {
		return gatewayUnit{}, errors.New("the VM's systemd did not describe the gateway's service")
	}
	return gatewayUnit{Active: values["ActiveState"] == "active" && values["MainPID"] != "0", PID: values["MainPID"],
		Restarts: values["NRestarts"], started: values["ExecMainStartTimestampMonotonic"]}, nil
}

// gatewayStopped proves, from the VM's systemd, that the gateway's service has no process. A
// VM that is not running has none.
func (a *Agent) gatewayStopped(ctx context.Context) bool {
	g, err := a.gateway(ctx)
	return err == nil && !g.Active && g.PID == "0"
}

// gatewayStart enables the gateway's service in the VM and starts it: from then on it starts
// with the VM. It is safe to repeat, and waits for a VM whose systemd is still booting.
func (a *Agent) gatewayStart(ctx context.Context) error {
	for try := 0; ; try++ {
		_, err := a.guestRoot(ctx, 2*time.Minute, "systemctl", "enable", "--now", GuestGateway)
		if err == nil {
			return nil
		}
		if try == 30 {
			return err
		}
		if err := sleep(ctx, a.Timing.Boot); err != nil {
			return err
		}
	}
}

// gatewayStop stops the gateway's service through the VM's systemd, which waits for its clean
// exit, clears a drain (the stop-gateway job, which also proves no gateway is left by Hermes's
// own account) and proves the service has no process. The VM stays up and the service stays
// enabled: the VM's next boot, or gatewayStart, runs it again.
func (a *Agent) gatewayStop(ctx context.Context) error {
	if _, err := a.guestRoot(ctx, 100*time.Second, "systemctl", "stop", GuestGateway); err != nil {
		return err
	}
	if result, err := a.call(ctx, 80*time.Second, "stop-gateway"); err != nil || result["status"] != "passed" {
		return errors.New("the stop-gateway job did not pass")
	}
	if !a.gatewayStopped(ctx) {
		return errors.New("the gateway's service still has a process")
	}
	return nil
}

// image is the image an agent's VM is created from, in msb's own cache.
func image(name string) string { return "troupe.local/" + name + ":vm" }

// policy is every agent's network: nothing leaves the VM but DNS and HTTPS to public addresses.
// A key is swapped in only on its own hosts, and "*" in the TLS bypass list leaves every other
// host's TLS untouched (the fork's patch; scope proves the msb in use has it).
var policy = []string{"--net-default-egress", "deny", "--net-rule", "allow@dns,allow@public:tcp:443", "--tls-bypass", "*"}

// runtimeMount is where microsandbox mounts its own runtime folder in every VM (its CA): the
// one host mount a VM always has.
const runtimeMount = "/.msb"

// dockerfile builds the VM's image: the kit's image with the agent's seeds laid over the kit's
// (owned by the agent, private to it). Everything else a VM needs is the kit's.
const dockerfile = `# syntax=docker/dockerfile:1.7
FROM docker.io/library/busybox:1.37 AS seeds
COPY --from=files home/ /out/home/agent/
RUN chown -R 1000:1000 /out/home/agent \
 && find /out/home/agent/.hermes -type d -exec chmod 700 {} + \
 && find /out/home/agent/.hermes -type f -exec chmod 600 {} +

FROM %s
COPY --from=seeds /out/ /
`

// build builds the VM's image with Docker. With load false it only proves the image builds
// (into the build cache, while an old VM still runs); with load true it hands the image to
// microsandbox and removes Docker's image of it (the build cache keeps its layers). The archive
// between the two is as large as the kit and holds the agent's seeds: it is a scratch file no
// folder lists, gone when this run ends, however it ends.
func (r *recreation) build(ctx context.Context, step string, load bool) error {
	k := r.o.Kit
	work, err := os.MkdirTemp("", "troupe-build-") // the build's context: only the Dockerfile
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if err := os.WriteFile(filepath.Join(work, "Dockerfile"), []byte(fmt.Sprintf(dockerfile, k.Reference)), 0o600); err != nil {
		return err
	}
	log, err := openLog(r.Runner.Log)
	if err != nil {
		return err
	}
	defer log.Close()
	logw := msb.LogWriter(log)
	docker := func(ctx context.Context, stdout io.Writer, limit time.Duration, args ...string) error {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stdout, cmd.Stderr = stdout, logw
		fmt.Fprintf(log, "$ docker %q\n", args)
		return cmd.Run()
	}
	// The agent's seeds are read from its own folder, the build's second context ("files"), so
	// nothing of them is copied on the host.
	tag := image(r.Name)
	args := []string{"buildx", "build", "-f", filepath.Join(work, "Dockerfile"), "--build-context", "files=" + filepath.Join(k.Folder, "files")}
	if !load {
		if err := docker(ctx, logw, time.Hour, append(args, "--output", "type=cacheonly", work)...); err != nil {
			return r.orInterrupted(ctx, Failure{step, "vm_image_build_failed"})
		}
		return nil
	}
	if err := docker(ctx, logw, time.Hour, append(args, "--load", "-t", tag, work)...); err != nil {
		return r.orInterrupted(ctx, Failure{step, "vm_image_build_failed"})
	}
	// Removed even when this run is interrupted.
	defer docker(context.WithoutCancel(ctx), logw, 2*time.Minute, "image", "rm", tag)
	archive, err := msb.Scratch()
	if err != nil {
		return err
	}
	defer archive.Close()
	if err := docker(ctx, archive, time.Hour, "save", tag); err != nil {
		return r.orInterrupted(ctx, Failure{step, "vm_image_save_failed"})
	}
	if _, err := r.Runner.Output(ctx, msb.Call{Args: []string{"load", "--input", msb.InputFile}, File: archive, Timeout: time.Hour}); err != nil {
		return r.orInterrupted(ctx, Failure{step, "vm_image_load_failed"})
	}
	return nil
}

// createArgs is the msb create call for the agent's VM: its size (fixed, so the maximum equals
// it), its disks, the network policy and one secret per service the agent has a key for. msb
// reads each key from the variable of that name in the call's environment; no key is an
// argument.
func (r *recreation) createArgs() []string {
	k := r.o.Kit
	args := []string{"create", image(r.Name), "--name", r.Name, "--pull", "never", "--init", "auto",
		"--cpus", fmt.Sprint(k.CPUs), "--max-cpus", fmt.Sprint(k.CPUs),
		"--memory", fmt.Sprintf("%dG", k.MemoryGiB), "--max-memory", fmt.Sprintf("%dG", k.MemoryGiB),
		"--root-disk", fmt.Sprintf("%dG", k.RootGiB)}
	if k.DockerGiB > 0 {
		args = append(args, "--mount-owned", fmt.Sprintf("/var/lib/docker:kind=disk,size=%dG", k.DockerGiB))
	}
	args = append(args, policy...)
	for _, svc := range r.o.Secrets.Services {
		args = append(args, "--secret", svc.Secret())
	}
	return args
}

// provision creates the agent's VM: it builds the image and creates the VM with the agent's
// keys in the call's environment only. The VM it leaves running belongs to no unit yet: adopt,
// which every run and every resumed run passes through, hands it to its host unit. The
// gateway's service is not enabled yet, so the fresh checks see a VM nothing has run in.
//
// creating.json says, before msb is asked, that a VM of this run may exist from here on; only
// cutover.json says which one it is. A VM between the two is unfinished and holds nothing: this
// run removes it when it fails there, and a later run that still finds one does (unfinished).
func (r *recreation) provision(ctx context.Context, step string) (err error) {
	r.Printer.Print(step, progress.Info, "Building "+r.Printer.Agent+"'s VM image from its kit and creating the VM")
	if err := r.build(ctx, step, true); err != nil {
		return err
	}
	keys, err := r.o.Secrets.Environ(ctx)
	if err != nil {
		return Failure{step, "secret_" + err.Error()}
	}
	if err := writeReceipt(r.t.file("creating.json"), map[string]any{"old_id": r.pre.OldID, "at": now()}); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			r.removeVM()
		}
	}()
	if _, err := r.Runner.Output(ctx, msb.Call{Args: r.createArgs(), Keys: keys, Timeout: 30 * time.Minute}); err != nil {
		return r.orInterrupted(ctx, Failure{step, "vm_create_failed"})
	}
	records, err := r.Runner.Inventory(ctx)
	newID := records[r.Name].ID
	if err != nil || newID == "" || newID == r.pre.OldID {
		return r.orInterrupted(ctx, Failure{step, "new_identity_invalid"})
	}
	return writeReceipt(r.t.file("cutover.json"), map[string]any{"created_at": now(), "old_id": r.pre.OldID,
		"new_id": newID, "target_hermes": r.pre.TargetHermes, "state": "created"})
}

// unfinished: the VM msb lists is one this run began to create and never recorded.
func (r *recreation) unfinished(id string) bool {
	return id != "" && id != r.pre.OldID && r.t.has("creating.json") && !r.t.has("cutover.json") && !r.t.has("activation-attempted.json")
}

// removeVM removes the agent's VM. Once begun it is not interrupted: a removal cut off midway
// could leave a VM that is listed but no longer whole.
func (r *recreation) removeVM() error {
	runner := r.Runner
	runner.Detached = true
	_, err := runner.Output(context.Background(), msb.Call{Args: []string{"remove", "--force", r.Name}, Timeout: 5 * time.Minute})
	return err
}

// discard removes the VM an earlier run of this creation made, so the creation makes it again.
// Only for a VM nothing has been set up in. Its receipts go with the new creation (forget).
func (r *recreation) discard(ctx context.Context) error {
	const step = "creation"
	r.Printer.Print(step, progress.Info, "Discarding the VM the earlier run made: an unfinished creation builds it again")
	if err := r.systemctl("stop", r.Unit()); err != nil {
		return Failure{step, "vm_unit_stop_failed"}
	}
	r.removeVM() // its effect is the proof
	if records, err := r.Runner.Inventory(ctx); err != nil || records[r.Name].ID != "" || !msb.Gone(r.Name) {
		return r.orInterrupted(ctx, Failure{step, "vm_not_removed"})
	}
	return nil
}

// forget drops what an earlier run recorded of a new VM that no longer exists and whose gateway
// was never started: the next one is created and checked from the start.
func (r *recreation) forget() error {
	for _, name := range []string{"cutover.json", "seeds.json", "fresh.json"} {
		if err := os.Remove(r.t.file(name)); err != nil && !os.IsNotExist(err) {
			return Failure{"creation", "earlier_receipt_not_removed"}
		}
	}
	return nil
}

// adopt makes the host unit the owner of the agent's VM and waits until the VM's services
// answer. It changes nothing when the unit already runs the VM, so a resumed run passes
// through it too: a VM left running outside the unit (the one create booted, or one an
// interrupted run left) is stopped and started again by the unit, and a stopped one is started.
// No VM is left running outside its unit.
func (a *Agent) adopt(ctx context.Context, step string) error {
	owned := func() bool {
		records, err := a.Runner.Inventory(ctx)
		return err == nil && unitState(a.Name) == "active" && records[a.Name].Status == "running"
	}
	if !owned() {
		// The unit may be retrying a start that cannot succeed while the VM runs outside it.
		if err := a.systemctl("stop", a.Unit()); err != nil {
			return Failure{step, "vm_unit_stop_failed"}
		}
		if records, err := a.Runner.Inventory(ctx); err != nil {
			return Failure{step, "inventory_unreadable"}
		} else if records[a.Name].Status == "running" {
			if _, err := a.Runner.Output(ctx, msb.Call{Args: stopArgs(a.Name), Timeout: 3 * time.Minute}); err != nil {
				return Failure{step, "vm_stop_failed"}
			}
		}
		if err := a.systemctl("start", a.Unit()); err != nil {
			return Failure{step, "vm_unit_start_failed"}
		}
		for try := 0; !owned(); try++ {
			if try == 45 {
				return Failure{step, "vm_not_running"}
			}
			if err := sleep(ctx, a.Timing.Boot); err != nil {
				return err
			}
		}
	}
	if err := a.settled(ctx); err != nil {
		return a.orInterrupted(ctx, Failure{step, "vm_services_not_ready"})
	}
	return nil
}

// orInterrupted is err, or ErrInterrupted when the operator interrupted the command.
func (a *Agent) orInterrupted(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ErrInterrupted
	}
	return err
}

// stopArgs shuts a VM down, with a budget for the guest's own shutdown; past it the call fails
// and the VM is left.
func stopArgs(name string) []string { return []string{"stop", "--timeout", "100", name} }

// scopeHost is the host scope asks: the registry the kits come from, which a creation has just
// reached from this machine and no kit swaps a key into.
const scopeHost = "ghcr.io"

// scope proves this msb leaves TLS alone on hosts no secret names. An msb without the
// catch-all bypass accepts "*" and silently inspects every host with its own certificate
// authority, which breaks every container and build in the VM; such a VM is refused here.
func (r *recreation) scope(ctx context.Context) error {
	for _, svc := range r.o.Secrets.Services {
		for _, host := range svc.Hosts {
			if host == scopeHost {
				return nil // the probe's host carries a key here: nothing to learn from it
			}
		}
	}
	result, err := r.call(ctx, time.Minute, "issuer", scopeHost)
	if errors.Is(err, ErrInterrupted) {
		return err
	}
	issuer, _ := result["organization"].(string)
	switch {
	case err != nil || result["status"] != "passed":
		return Failure{"creation", "tls_scope_unproven; the VM could not reach " + scopeHost}
	case strings.EqualFold(strings.TrimSpace(issuer), "microsandbox"):
		return Failure{"creation", "msb_inspects_every_host; this msb lacks the catch-all TLS bypass that troupe's own has"}
	}
	return nil
}

// settled waits until the VM's own systemd answers after a boot and, when the VM has a Docker
// disk, until Docker runs. msb returns from a create or a start before systemd is up (systemctl
// then says the system is offline), and Docker starts some seconds later still; the kit's
// Docker units run only where /var/lib/docker is a mount, so a VM without that disk has no
// Docker to wait for. Every later systemctl call and the fresh checks rely on this.
const settledScript = `case "$(systemctl is-system-running 2>/dev/null)" in running|degraded) ;; *) exit 1 ;; esac
! mountpoint -q /var/lib/docker || systemctl is-active --quiet docker.service`

func (a *Agent) settled(ctx context.Context) error {
	for try := 0; ; try++ {
		_, err := a.guestRoot(ctx, 30*time.Second, "sh", "-c", settledScript)
		if err == nil {
			return nil
		}
		if try == 60 {
			return err
		}
		if err := sleep(ctx, a.Timing.Boot); err != nil {
			return err
		}
	}
}

// VMStart is the host unit's ExecStart: it gives the agent's keys to msb start in that
// process's environment only. The VM process msb leaves behind is the unit's.
func VMStart(ctx context.Context, runner msb.Runner, name string, keys []string) error {
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, runner.Program(), "start", name)
	cmd.Env = msb.KeyEnv(keys)
	// msb's own words go to the unit's journal, capped and escaped: they name the failure and
	// never a key.
	out := &capped{left: 4096}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("msb start %s: %v: %s", name, err, Printable(out.String()))
	}
	return nil
}

// capped keeps the first bytes written to it and drops the rest.
type capped struct {
	bytes.Buffer
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	if keep := min(len(p), c.left); keep > 0 {
		c.Buffer.Write(p[:keep])
		c.left -= keep
	}
	return len(p), nil
}

// VMStop is the host unit's ExecStop: it stops the gateway through the VM's systemd (which
// waits for its clean exit), clears a drain so the next start takes work, then shuts the VM
// down. A VM that is already gone is not a failure.
func (a *Agent) VMStop(ctx context.Context) error {
	records, err := a.Runner.Inventory(ctx)
	if err != nil {
		return Failure{"vm_stop", "inventory_unreadable"}
	}
	if records[a.Name].Status != "running" {
		return nil
	}
	a.guestRoot(ctx, 100*time.Second, "systemctl", "stop", GuestGateway)
	a.call(ctx, 80*time.Second, "stop-gateway")
	if _, err := a.Runner.Output(ctx, msb.Call{Args: stopArgs(a.Name), Timeout: 3 * time.Minute}); err != nil {
		return Failure{"vm_stop", "vm_stop_failed"}
	}
	return nil
}

// removeImage removes the agent's VM image from microsandbox's cache; a missing one is fine.
func (a *Agent) removeImage(ctx context.Context) {
	a.Runner.Output(ctx, msb.Call{Args: []string{"image", "remove", image(a.Name)}, Timeout: 5 * time.Minute})
}
