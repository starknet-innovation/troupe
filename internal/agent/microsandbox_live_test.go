package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/starknet-innovation/troupe/internal/guest"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/sbx"
	"github.com/starknet-innovation/troupe/internal/secret"
)

// TestMicrosandboxLive creates a real throwaway VM with microsandbox from a published kit and
// takes it through what a creation does after the keys are stored: the image build, the VM
// with one secret, the fresh checks, the gateway, a stop and a second start. It needs msb, Docker
// with the kit's image readable, and a stored key, so it runs only when asked:
//
//	TROUPE_MSB_LIVE=REGISTRY/TYPE:VERSION  the kit
//	TROUPE_MSB_LIVE_KEY=AGENT/SERVICE      a stored key to inject (such as labs/venice)
//	TROUPE_MSB_HOME                        a scratch microsandbox home (required: never troupe's own)
//
// It spends no inference: the gateway starts with every messaging platform off.
func TestMicrosandboxLive(t *testing.T) {
	reference, key := os.Getenv("TROUPE_MSB_LIVE"), os.Getenv("TROUPE_MSB_LIVE_KEY")
	if reference == "" {
		t.Skip("set TROUPE_MSB_LIVE to run against a real microsandbox")
	}
	owner, service, ok := strings.Cut(key, "/")
	if !ok || os.Getenv("TROUPE_MSB_HOME") == "" {
		t.Fatal("TROUPE_MSB_LIVE_KEY=AGENT/SERVICE and TROUPE_MSB_HOME are required")
	}
	const name = "troupe-live-lab"
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	work := t.TempDir()
	folder := filepath.Join(work, "agent")
	seed := filepath.Join(folder, "files", "home", ".hermes", "live-seed.txt")
	if err := os.MkdirAll(filepath.Dir(seed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seed, []byte("seeded\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	a := &Agent{Name: name, Command: "live", Timing: DefaultTiming(),
		Printer: &progress.Printer{Agent: "Live", Out: &out, Err: &out, Now: time.Now},
		Runner:  sbx.Runner{Backend: sbx.Microsandbox, Log: filepath.Join(work, "native.log")}}
	store := &secret.Store{Agent: owner, Root: secret.DefaultRoot(), Runner: a.Runner,
		Services: []secret.Service{{Name: service, Env: "VENICE_API_KEY", Hosts: []string{"api.venice.ai"}}}}
	r := &recreation{Agent: a, o: RecreateOptions{Secrets: store,
		Kit: &Kit{Agent: name, Folder: folder, Reference: reference, CPUs: 4, MemoryGiB: 6, RootGiB: 30, DockerGiB: 10}}}
	r.t = transaction{base: work, current: filepath.Join(work, "current")}
	if err := os.MkdirAll(r.t.current, 0o700); err != nil {
		t.Fatal(err)
	}
	fail := func(what string, err error) {
		t.Helper()
		log, _ := os.ReadFile(a.Runner.Log)
		tail := string(log)
		if len(tail) > 3000 {
			tail = tail[len(tail)-3000:]
		}
		t.Fatalf("%s: %v\n%s", what, err, tail)
	}
	remove := func() {
		a.Runner.Output(context.Background(), sbx.Call{Args: []string{"rm", name, "--force"}, Timeout: 5 * time.Minute})
		a.microRemoveImage(context.Background())
	}
	remove()
	defer remove()

	if err := r.microBuild(ctx, "creation"); err != nil {
		fail("image", err)
	}
	keys, err := store.Environ(ctx)
	if err != nil {
		fail("keys", err)
	}
	conf, err := r.microSecrets()
	if err != nil {
		fail("secrets", err)
	}
	secrets := filepath.Join(work, "secrets.yaml")
	if err := os.WriteFile(secrets, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Runner.MicroCall(ctx, sbx.Call{Args: r.microCreateArgs(secrets), Keys: keys, Timeout: 30 * time.Minute}); err != nil {
		fail("create", err)
	}
	records, err := a.Runner.Inventory(ctx)
	first := records[name]
	if err != nil || first.Status != "running" || first.ID == "" || first.CPUs != 4 || first.MemoryMiB != 6*1024 {
		t.Fatalf("inventory after create: %+v %v", first, err)
	}
	// The key never enters the VM: its environment holds the placeholder.
	seen, err := a.Runner.Output(ctx, sbx.Call{Args: []string{"exec", name, "sh", "-c", "printf %s \"$VENICE_API_KEY\"; cat /home/agent/.hermes/live-seed.txt"}, Private: true})
	// What the VM holds is never printed: if this fails, it may be the key.
	for _, line := range keys {
		if _, value, _ := strings.Cut(line, "="); strings.Contains(string(seen), value) {
			t.Fatal("the VM's environment holds the key")
		}
	}
	if err != nil || string(seen) != nativePlaceholder+"seeded\n" {
		t.Fatalf("placeholder and seed in the VM: %d bytes, not the expected ones (%v)", len(seen), err)
	}

	if err := a.microSettled(ctx); err != nil {
		fail("services", err)
	}
	// This msb leaves TLS alone on hosts no secret names (a creation refuses one that does not).
	if err := r.microScope(ctx); err != nil {
		fail("tls scope", err)
	}
	// The fresh checks, as a creation runs them (the config's hash matters only to a backup,
	// and the image keeps none).
	sum, err := a.Runner.Output(ctx, sbx.Call{Args: []string{"exec", name, "sha256sum", "/home/agent/.hermes/config.yaml"}, Private: true})
	if err != nil || len(sum) < 64 {
		fail("config hash", err)
	}
	request, _ := json.Marshal(map[string]any{"cpus": 4, "memory_gib": 6, "config_sha256": string(sum[:64]), "root_gib": 30, "docker_gib": 10,
		"runtime_mounts": []string{microRuntime}})
	answer, err := guest.RunRequest(ctx, a.Runner, 5*time.Minute, name, request, "fresh")
	if err != nil || !strings.Contains(string(lastLine(answer)), `"passed"`) {
		fail("fresh checks: "+string(lastLine(answer)), err)
	}

	// The gateway, with every platform off so it needs no token and makes no model call.
	if _, err := a.Runner.Output(ctx, sbx.Call{Args: []string{"exec", name, "/home/agent/.local/bin/hermes", "config", "set", "platforms.slack.enabled", "false"}, Private: true}); err != nil {
		fail("slack off", err)
	}
	ready := func(what string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			result, err := a.call(ctx, 2*time.Minute, "ready")
			if err == nil && result["status"] == "passed" {
				return
			}
			if time.Now().After(deadline) {
				fail(what+": gateway not ready", err)
			}
			time.Sleep(3 * time.Second)
		}
	}
	if err := a.microGatewayStart(ctx); err != nil {
		fail("gateway start", err)
	}
	// The gateway, in its own environment, trusts the host its key is for: msb answers for that
	// host with its own certificate authority. Only a TLS handshake: no request, no inference.
	trusted := `set -eu
pid=$(systemctl show -p MainPID --value ` + GuestGateway + `)
bundle=$(tr '\0' '\n' </proc/"$pid"/environ | sed -n 's/^SSL_CERT_FILE=//p')
env -i ${bundle:+SSL_CERT_FILE="$bundle"} /usr/bin/python3 -I -c '
import socket, ssl
with socket.create_connection(("api.venice.ai", 443), timeout=20) as raw:
    ssl.create_default_context().wrap_socket(raw, server_hostname="api.venice.ai").close()'`
	if err := a.guestRoot(ctx, time.Minute, "sh", "-c", trusted); err != nil {
		fail("the gateway's trust of its provider", err)
	}
	ready("first start")

	// A stop shuts the gateway and the VM down; a start with the keys brings both back, the
	// gateway by the VM's own systemd, in the same VM.
	if err := a.VMStop(ctx); err != nil {
		fail("stop", err)
	}
	if records, err := a.Runner.Inventory(ctx); err != nil || records[name].Status != "stopped" || !sbx.MicroGone(name) {
		t.Fatalf("after stop: %+v %v gone=%v", records[name], err, sbx.MicroGone(name))
	}
	if err := VMStart(ctx, a.Runner, name, keys); err != nil {
		fail("second start", err)
	}
	if records, err := a.Runner.Inventory(ctx); err != nil || records[name].Status != "running" || records[name].ID != first.ID {
		t.Fatalf("after start: %+v %v", records[name], err)
	}
	ready("second start")
	kept, err := a.Runner.Output(ctx, sbx.Call{Args: []string{"exec", name, "cat", "/home/agent/.hermes/live-seed.txt"}, Private: true})
	if err != nil || string(kept) != "seeded\n" {
		t.Fatalf("the VM's disk after a restart: %q %v", kept, err)
	}
}
