package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/sbx"
	"github.com/starknet-innovation/troupe/internal/secret"
)

func TestCreateBackendAcceptsOnlyTheTwoBackends(t *testing.T) {
	for _, flag := range []string{"", "sbx"} {
		if got, err := createBackend(flag); err != nil || got != "" {
			t.Errorf("%q: %q %v", flag, got, err)
		}
	}
	if _, err := createBackend("firecracker"); err == nil {
		t.Error("an unknown backend was accepted")
	}
	// microsandbox needs its program: without it the creation stops before anything is asked.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TROUPE_MSB_HOME", "")
	if _, err := createBackend(sbx.Microsandbox); err == nil || !strings.Contains(err.Error(), "msb") {
		t.Errorf("without msb: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "msb"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if got, err := createBackend(sbx.Microsandbox); err != nil || got != sbx.Microsandbox {
		t.Errorf("with msb: %q %v", got, err)
	}
	// The agent's unit would not find a VM kept in a scratch state folder.
	t.Setenv("TROUPE_MSB_HOME", t.TempDir())
	if _, err := createBackend(sbx.Microsandbox); err == nil {
		t.Error("a creation into a scratch microsandbox home was accepted")
	}
}

func TestOnlySupportedCommandsReachAMicrosandboxAgent(t *testing.T) {
	for _, command := range []string{"create", "start", "stop", "chat", "drain", "delete", "vm"} {
		if !microCommands[command] {
			t.Errorf("%s is refused", command)
		}
	}
	for _, command := range []string{"reset", "resize", "upgrade", "restart", "secret", "reseed", "gateway"} {
		if microCommands[command] {
			t.Errorf("%s is allowed, and has no microsandbox form", command)
		}
	}
}

func kitWith(t *testing.T, services string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, secret.ServicesFile), []byte(services), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMicroServicesGiveEveryServiceAVariableAndHosts(t *testing.T) {
	base := kitWith(t, `{"services": [
	 {"name": "venice", "prompt": "Key", "delivery": "native", "domains": ["api.venice.ai"]},
	 {"name": "chat-bot", "prompt": "Token", "delivery": "placeholder", "env": "CHAT_BOT_TOKEN", "hosts": ["chat.example.com"], "placeholder": "sbx-cs-{agent}-chat-bot"}]}`)
	got, err := microServices([]secret.Service{{Name: "venice"},
		{Name: "chat-bot", Placeholder: true, Env: "CHAT_BOT_TOKEN", Hosts: []string{"chat.example.com"}, Value: "sbx-cs-ada-chat-bot"}}, base)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Env != "VENICE_API_KEY" || len(got[0].Hosts) != 1 || got[0].Hosts[0] != "api.venice.ai" {
		t.Errorf("native service: %+v", got[0])
	}
	// The placeholder the agent's .env holds is microsandbox's, which the VM's proxy swaps.
	// It travels in a variable of its own: the VM's environment must not hold one named like
	// the real token before the agent's .env is given it (a kit's seed check refuses that).
	// The placeholder the agent's .env holds stays the kit's, as on Docker Sandbox.
	if got[1].Value != "sbx-cs-ada-chat-bot" || got[1].Env != "CHAT_BOT_TOKEN" || got[1].Variable() != "TROUPE_CHAT_BOT_TOKEN" {
		t.Errorf("placeholder service: %+v", got[1])
	}
	if got[0].Variable() != "VENICE_API_KEY" {
		t.Errorf("a native service's tool reads its own variable: %+v", got[0])
	}
}

func TestMicroServicesRefuseANativeServiceWithNoKnownVariable(t *testing.T) {
	base := kitWith(t, `{"services": [{"name": "mystery", "prompt": "Key", "delivery": "native", "domains": ["api.example.com"]}]}`)
	if _, err := microServices([]secret.Service{{Name: "mystery"}}, base); err == nil || !strings.Contains(err.Error(), "mystery") {
		t.Fatalf("err %v", err)
	}
	// A service the kit does not declare at all is refused too.
	if _, err := microServices([]secret.Service{{Name: "venice"}}, base); err == nil {
		t.Fatal("an undeclared service was accepted")
	}
}

func TestVMUnitStartsAndStopsThroughTroupeAndHoldsNoKey(t *testing.T) {
	unit, err := fillUnit("hermes-vm@.service", "/opt/bin/troupe", "operator", "/home/operator")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Type=forking", "User=operator", "ExecCondition=/opt/bin/troupe guard check %i",
		"ExecStart=/opt/bin/troupe vm start %i", "ExecStop=/opt/bin/troupe vm stop %i", "Restart=always"} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	if !strings.Contains(unit, "TimeoutStopSec=420") {
		t.Error("the stop budget is shorter than the gateway's stop, the drain clear and the VM's shutdown together")
	}
	for _, never := range []string{"Environment", "LoadCredential", "sbx", "guard probe"} {
		if strings.Contains(unit, never) {
			t.Errorf("unit has %q", never)
		}
	}
}
