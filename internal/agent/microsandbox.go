package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/sbx"
)

// A microsandbox agent's VM runs systemd as its first process, and the gateway as a service of
// it: microsandbox keeps a VM running with nothing attached, so there is no holder and no
// attached gateway session, and stopping the VM stops the gateway as any machine's shutdown
// would. The host unit (hermes-vm@NAME) owns the VM process and gives it the agent's keys.

// MicroUnit is a microsandbox agent's host unit; GuestGateway is the gateway's unit in its VM.
const (
	MicroUnitPrefix = "hermes-vm@"
	GuestGateway    = "hermes-gateway.service"
)

// microImage is the image a microsandbox agent's VM is created from, in msb's own cache.
func microImage(name string) string { return "troupe.local/" + name + ":vm" }

// MicroPolicy is the network policy of a microsandbox agent: nothing leaves the VM but DNS and
// HTTPS to public addresses, which is what the published kits declare for Docker Sandbox
// ("**:443"). Keys are injected only on their own hosts, and "*" in the TLS bypass list leaves
// every other host's TLS untouched (the fork's patch), as Docker Sandbox's proxy does.
var microPolicy = []string{"--net-default-egress", "deny", "--net-rule", "allow@dns,allow@public:tcp:443", "--tls-bypass", "*"}

// microRuntime is where microsandbox mounts its own runtime folder in every VM (the VM's root
// filesystem layers and its CA): the one host mount a microsandbox VM always has.
const microRuntime = "/.msb"

// safeRoot is where Hermes may write, the same value a Docker Sandbox agent's environment has.
const safeRoot = "HERMES_WRITE_SAFE_ROOT=/home/agent/.hermes:/home/agent/workspace"

// microDockerfile builds the VM's image: the published kit, systemd as its init with the
// gateway as a service, Docker's image store kept on the Docker disk, and the agent's seeds
// laid over the kit's exactly as the Docker Sandbox mixin lays them (owned by the agent,
// private to it).
const microDockerfile = `# syntax=docker/dockerfile:1.7
FROM docker.io/library/busybox:1.37 AS seeds
COPY --from=files home/ /out/home/agent/
RUN chown -R 1000:1000 /out/home/agent \
 && find /out/home/agent/.hermes -type d -exec chmod 700 {} + \
 && find /out/home/agent/.hermes -type f -exec chmod 600 {} +

FROM %s
USER root
RUN apt-get update \
 && apt-get install -y --no-install-recommends systemd systemd-sysv \
 && rm -rf /var/lib/apt/lists/*
COPY troupe-vm/hermes-gateway.service /etc/systemd/system/hermes-gateway.service
COPY troupe-vm/containerd.toml /etc/containerd/config.toml
COPY --chmod=644 troupe-vm/gitconfig /etc/troupe/gitconfig
# Hermes backs its config up each time the kit's build changes it (a plugin install). Those are
# the build's, not an agent's: the fresh checks allow no backup but the seeded config's.
RUN systemctl mask systemd-networkd-wait-online.service getty@tty1.service \
 && rm -rf /home/agent/.hermes/backups \
 && printf '[include]\n\tpath = /etc/troupe/gitconfig\n' >> /etc/gitconfig
COPY --from=seeds /out/ /
USER agent
`

var gitHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// gitVariable is the variable of the native service whose key Git sends too.
const gitVariable = "GH_TOKEN"

// microGitConfig is the VM's system Git configuration: for each host of the service whose key
// Git uses, a credential helper that answers with the placeholder. Docker Sandbox adds a
// host's key to a request that carries none; msb only swaps a placeholder the request holds,
// so Git, which sends nothing unasked, must send it. Empty for a kit with no such service.
func (r *recreation) microGitConfig() string {
	var conf strings.Builder
	for _, svc := range r.o.Secrets.Services {
		if svc.Placeholder || svc.Variable() != gitVariable {
			continue
		}
		for _, host := range svc.Hosts {
			if !gitHost.MatchString(host) {
				continue // a pattern, not one host: Git has no section for it
			}
			fmt.Fprintf(&conf, "[credential \"https://%s\"]\n\thelper = \"!f() { echo username=x-access-token; echo password=%s; }; f\"\n",
				host, nativePlaceholder)
		}
	}
	return conf.String()
}

// guestUnit is the gateway's service in the VM. It takes the placeholders and the image's own
// settings from the VM's environment (PassEnvironment), never a key: keys stay on the host.
const guestUnit = `[Unit]
Description=Hermes gateway
After=network.target docker.service

[Service]
Type=simple
User=agent
WorkingDirectory=/home/agent/workspace
PassEnvironment=%s
ExecStart=/home/agent/.local/bin/hermes gateway run --replace --external-supervisor
Restart=always
RestartSec=5
TimeoutStopSec=90
KillMode=mixed

[Install]
WantedBy=multi-user.target
`

// containerdConfig keeps containerd's store on the Docker disk: under systemd Docker uses the
// system containerd, whose default store is on the root disk.
const containerdConfig = `version = 3
root = "/var/lib/docker/containerd"
`

// microEnvNames are the variables the gateway's service takes from the VM's environment: the
// image's own (its PATH and tool settings), the agent's placeholders and Hermes's write root.
// microTrust are the variables msb sets in the VM to name its certificate authority.
var microTrust = []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"}

func (r *recreation) microEnvNames(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format",
		"{{range .Config.Env}}{{println .}}{{end}}", r.o.Kit.Reference).Output()
	if err != nil {
		return nil, err
	}
	names := map[string]bool{"HERMES_WRITE_SAFE_ROOT": true}
	// msb answers for the hosts a key is for with its own certificate authority, and says where
	// that authority is with these: without them the gateway trusts no such host, its model
	// provider first.
	for _, name := range microTrust {
		names[name] = true
	}
	for _, line := range strings.Split(string(out), "\n") {
		if name, _, ok := strings.Cut(line, "="); ok && envLine.MatchString(name+"=") {
			names[name] = true
		}
	}
	// A native service's tool reads its variable; a placeholder service's is in the agent's
	// .env, so the gateway needs nothing of it from the VM's environment.
	for _, svc := range r.o.Secrets.Services {
		if !svc.Placeholder {
			names[svc.Variable()] = true
		}
	}
	var sorted []string
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	return sorted, nil
}

// microBuild builds the VM's image with Docker and hands it to microsandbox, keeping no copy
// in Docker.
func (r *recreation) microBuild(ctx context.Context, step string) error {
	k := r.o.Kit
	if k.Reference == "" {
		return Failure{step, "microsandbox_needs_a_published_kit"}
	}
	names, err := r.microEnvNames(ctx)
	if err != nil {
		return Failure{step, "kit_image_unreadable"}
	}
	work, err := os.MkdirTemp(r.t.current, "vm-image-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	files := map[string]string{
		"Dockerfile":                       fmt.Sprintf(microDockerfile, k.Reference),
		"troupe-vm/hermes-gateway.service": fmt.Sprintf(guestUnit, strings.Join(names, " ")),
		"troupe-vm/containerd.toml":        containerdConfig,
		"troupe-vm/gitconfig":              r.microGitConfig(),
	}
	for name, text := range files {
		path := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			return err
		}
	}
	// The agent's seeds are read from its own folder, the build's second context ("files"), so
	// nothing of them is copied on the host.
	tag := microImage(r.Name)
	log, err := openLog(r.Runner.Log)
	if err != nil {
		return err
	}
	defer log.Close()
	logw := sbx.LogWriter(log)
	run := func(timeout time.Duration, name string, args ...string) error {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stdout, cmd.Stderr = logw, logw
		fmt.Fprintf(log, "$ %s %q\n", name, args)
		return cmd.Run()
	}
	if err := run(time.Hour, "docker", "buildx", "build", "--load", "-t", tag, "-f", filepath.Join(work, "Dockerfile"),
		"--build-context", "files="+filepath.Join(k.Folder, "files"), work); err != nil {
		return Failure{step, "vm_image_build_failed"}
	}
	// Docker's copy holds the agent's seeds: it is removed even when this run is interrupted.
	defer func() {
		cmd := exec.Command("docker", "image", "rm", tag)
		cmd.Stdout, cmd.Stderr = logw, logw
		cmd.Run()
	}()
	archive := filepath.Join(work, "image.tar")
	if err := run(time.Hour, "docker", "save", "-o", archive, tag); err != nil {
		return Failure{step, "vm_image_save_failed"}
	}
	if _, err := r.Runner.MicroCall(ctx, sbx.Call{Args: []string{"load", "--input", archive}, Timeout: time.Hour}); err != nil {
		return Failure{step, "vm_image_load_failed"}
	}
	return nil
}

// microCreateArgs is the msb create call for the agent's VM: its declared size (fixed, so the
// maximum equals it), its disks, the network policy and its secrets, declared in the file conf
// (microSecrets).
func (r *recreation) microCreateArgs(conf string) []string {
	k := r.o.Kit
	args := []string{"create", microImage(r.Name), "--name", r.Name, "--pull", "never", "--init", "auto",
		"--cpus", fmt.Sprint(k.CPUs), "--max-cpus", fmt.Sprint(k.CPUs),
		"--memory", fmt.Sprintf("%dG", k.MemoryGiB), "--max-memory", fmt.Sprintf("%dG", k.MemoryGiB),
		"--root-disk", fmt.Sprintf("%dG", k.RootGiB), "--env", safeRoot}
	if k.DockerGiB > 0 {
		args = append(args, "--mount-owned", fmt.Sprintf("/var/lib/docker:kind=disk,size=%dG", k.DockerGiB))
	}
	return append(append(args, microPolicy...), "--secret-conf", conf)
}

// nativePlaceholder is what a VM holds in place of a native service's key. It is the value
// the kits' own scripts send for such a key (Docker Sandbox's), so a kit runs unchanged.
const nativePlaceholder = "proxy-managed"

// microSecrets is msb's declaration of the agent's secrets, one per service: the variable its
// key travels in (msb reads the key from that variable in the environment of each start), the
// placeholder the VM sends in the key's place, and the hosts msb swaps it for the key on. It
// holds no key. A placeholder service keeps the placeholder its kit gave it, so the agent's
// .env is the same on both backends.
func (r *recreation) microSecrets() (string, error) {
	var conf strings.Builder
	for _, svc := range r.o.Secrets.Services {
		placeholder := nativePlaceholder
		if svc.Placeholder {
			placeholder = svc.Value
		}
		if !envLine.MatchString(svc.Variable()+"=") || len(placeholder) < 8 || len(svc.Hosts) == 0 {
			return "", fmt.Errorf("%s_not_declarable", svc.Name)
		}
		hosts := make([]string, len(svc.Hosts))
		for i, host := range svc.Hosts {
			hosts[i] = strconv.Quote(host)
		}
		fmt.Fprintf(&conf, "%s:\n  value: { \"$msb_env\": %s }\n  placeholder: %s\n  allow: [%s]\n",
			svc.Variable(), strconv.Quote(svc.Variable()), strconv.Quote(placeholder), strings.Join(hosts, ", "))
	}
	return conf.String(), nil
}

// provisionMicro creates the agent's VM with microsandbox: it builds the image and creates the
// VM with the agent's keys in the call's environment only. The VM it leaves running belongs
// to no unit yet: adoptMicro, which every run and every resumed run passes through, hands it
// to its host unit. The gateway's service is not enabled yet, so the fresh checks see a VM
// nothing has run in.
func (r *recreation) provisionMicro(ctx context.Context, step string) error {
	r.Printer.Print(step, progress.Info, "Building "+r.Printer.Agent+"'s VM image from the published kit and creating the VM")
	if err := r.microBuild(ctx, step); err != nil {
		return err
	}
	keys, err := r.o.Secrets.Environ(ctx)
	if err != nil {
		return Failure{step, "secret_" + err.Error()}
	}
	conf, err := r.microSecrets()
	if err != nil {
		return Failure{step, "secret_" + err.Error()}
	}
	if err := os.WriteFile(r.t.file("secrets.yaml"), []byte(conf), 0o600); err != nil {
		return err
	}
	if _, err := r.Runner.MicroCall(ctx, sbx.Call{Args: r.microCreateArgs(r.t.file("secrets.yaml")), Keys: keys, Timeout: 30 * time.Minute}); err != nil {
		return Failure{step, "sandbox_create_failed"}
	}
	records, err := r.Runner.Inventory(ctx)
	newID := records[r.Name].ID
	if err != nil || newID == "" || newID == r.pre.OldID {
		return Failure{step, "new_identity_invalid"}
	}
	return writeReceipt(r.t.file("cutover.json"), map[string]any{"created_at": now(), "old_id": r.pre.OldID,
		"new_id": newID, "target_hermes": r.pre.TargetHermes, "state": "created"})
}

// discardMicro removes the VM an earlier run of this creation made and its receipt, so the
// creation makes it again. Only for a VM nothing has been set up in.
func (r *recreation) discardMicro(ctx context.Context) error {
	const step = "creation"
	r.Printer.Print(step, progress.Info, "Discarding the VM the earlier run made: an unfinished creation builds it again")
	if err := r.systemctl("stop", r.Unit()); err != nil {
		return Failure{step, "vm_unit_stop_failed"}
	}
	if _, err := r.Runner.Output(ctx, sbx.Call{Args: []string{"rm", r.Name, "--force"}, Timeout: 5 * time.Minute}); err != nil {
		return Failure{step, "sandbox_remove_failed"}
	}
	if records, err := r.Runner.Inventory(ctx); err != nil || records[r.Name].ID != "" || !r.vmGone(r.Name) {
		return Failure{step, "sandbox_not_removed"}
	}
	// msb's copy of the image goes too: the creation loads the one it builds.
	r.microRemoveImage(ctx)
	if err := os.Remove(r.t.file("cutover.json")); err != nil {
		return Failure{step, "cutover_receipt_not_removed"}
	}
	// The new VM passes its fresh checks itself.
	if err := os.Remove(r.t.file("seeds.json")); err != nil && !os.IsNotExist(err) {
		return Failure{step, "seed_receipt_not_removed"}
	}
	return nil
}

// adoptMicro makes the host unit the owner of the agent's VM and waits until the VM's services
// answer. It changes nothing when the unit already runs the VM, so a resumed run passes
// through it too: a VM left running outside the unit (the one create booted, or one an
// interrupted run left) is stopped and started again by the unit, and a stopped one is started.
// No VM is left running outside its unit.
func (r *recreation) adoptMicro(ctx context.Context) error {
	const step = "creation"
	owned := func() bool {
		records, err := r.Runner.Inventory(ctx)
		return err == nil && r.active() && records[r.Name].Status == "running" && r.mainPID() != "0" && r.mainPID() != ""
	}
	if !owned() {
		// The unit may be retrying a start that cannot succeed while the VM runs outside it.
		if err := r.systemctl("stop", r.Unit()); err != nil {
			return Failure{step, "vm_unit_stop_failed"}
		}
		if records, err := r.Runner.Inventory(ctx); err != nil {
			return Failure{step, "inventory_unreadable"}
		} else if records[r.Name].Status == "running" {
			if _, err := r.Runner.Output(ctx, sbx.Call{Args: []string{"stop", r.Name}, Timeout: 3 * time.Minute}); err != nil {
				return Failure{step, "sandbox_stop_failed"}
			}
		}
		if err := r.systemctl("start", r.Unit()); err != nil {
			return Failure{step, "vm_unit_start_failed"}
		}
		for try := 0; !owned(); try++ {
			if try == 45 {
				return Failure{step, "sandbox_not_running"}
			}
			if err := sleep(ctx, 2*time.Second); err != nil {
				return err
			}
		}
	}
	if err := r.microSettled(ctx); err != nil {
		return Failure{step, "vm_services_not_ready"}
	}
	if err := r.microScope(ctx); err != nil {
		return err
	}
	r.Printer.Print(step, progress.Info, "The new VM is running")
	return nil
}

// scopeHost is the host microScope asks: the registry the kits come from, which a creation has
// just reached from this machine and no kit injects a key into.
const scopeHost = "ghcr.io"

// microScope proves this msb leaves TLS alone on hosts no secret names. An msb without the
// catch-all bypass accepts "*" and silently inspects every host with its own certificate
// authority, which breaks every container and build in the VM; such a VM is refused here.
func (r *recreation) microScope(ctx context.Context) error {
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
		return Failure{"creation", "msb_inspects_every_host; this msb lacks the catch-all TLS bypass (see the README)"}
	}
	return nil
}

// microSettled waits until the VM's own services answer after a boot: Docker, when the VM has
// a Docker disk, starts some seconds after the VM does, and the fresh checks ask it.
func (a *Agent) microSettled(ctx context.Context) error {
	for try := 0; ; try++ {
		err := a.guestRoot(ctx, 30*time.Second, "sh", "-c", "! command -v dockerd >/dev/null || systemctl is-active --quiet docker.service")
		if err == nil {
			return nil
		}
		if try == 60 {
			return err
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

// guestRoot runs a command in the VM as root, for its own systemd.
func (a *Agent) guestRoot(ctx context.Context, timeout time.Duration, command ...string) error {
	_, err := a.Runner.MicroCall(ctx, sbx.Call{Args: sbx.MicroExec(a.Name, "", "root", false, command...), Timeout: timeout, Private: true})
	return err
}

// microGatewayStart enables the gateway's service in the VM and starts it: from then on it
// starts with the VM. It is safe to repeat, and waits for a VM whose systemd is still booting.
func (a *Agent) microGatewayStart(ctx context.Context) error {
	for try := 0; ; try++ {
		err := a.guestRoot(ctx, 2*time.Minute, "systemctl", "enable", "--now", GuestGateway)
		if err == nil {
			return nil
		}
		if try == 30 {
			return err
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

// VMStart is the host unit's ExecStart for a microsandbox agent: it reads the agent's keys,
// gives them to msb start in that process's environment only and becomes it. The VM process
// msb leaves behind is the unit's.
func VMStart(ctx context.Context, runner sbx.Runner, name string, keys []string) error {
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	if err := sbx.EnsureMicroHome(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, runner.Program(), "start", name)
	cmd.Env = sbx.MicroKeyEnv(keys)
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
// waits for its clean exit), clears a drain as the Docker Sandbox stop does, then shuts the
// VM down. A VM that is already gone is not a failure.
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
	if _, err := a.Runner.Output(ctx, sbx.Call{Args: []string{"stop", a.Name}, Timeout: 3 * time.Minute}); err != nil {
		return Failure{"vm_stop", "vm_stop_failed"}
	}
	return nil
}

// microRemoveImage removes the agent's VM image from microsandbox's cache; a missing one is fine.
func (a *Agent) microRemoveImage(ctx context.Context) {
	a.Runner.MicroCall(ctx, sbx.Call{Args: []string{"image", "remove", microImage(a.Name)}, Timeout: 5 * time.Minute})
}
