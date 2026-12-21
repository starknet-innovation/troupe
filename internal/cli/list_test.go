package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unit makes the fake systemctl answer "show" for every unit with these two properties.
func unit(t *testing.T, bin, active, file string) {
	t.Helper()
	active, sub, _ := strings.Cut(active, "/")
	os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho ActiveState="+active+"\necho SubState="+sub+"\necho UnitFileState="+file+"\n"), 0o755)
}

func vm(bin, status string) {
	os.WriteFile(filepath.Join(bin, "ls.json"), []byte(`[{"name":"jane","created_at":"2026-01-02T03:04:05Z","status":"`+status+`"}]`), 0o644)
}

// list's state is the first that holds: msb unreadable, no VM, a failed unit or one systemd
// keeps starting again, a starting one, a VM running with its unit down, a running VM, else
// stopped. It asks msb for its list only: no inspect (which prints a VM's environment) and
// nothing in a VM, and it never asks for sudo or leaves a log behind.
func TestListStates(t *testing.T) {
	for want, c := range map[string]struct{ status, active string }{
		"no VM":                    {"", "failed"},
		"failed":                   {"Running", "failed"},
		"failed ":                  {"Stopped", "activating/auto-restart"},
		"starting":                 {"Running", "activating/start"},
		"running outside its unit": {"Running", "inactive"},
		"running":                  {"Running", "active"},
		"stopped":                  {"Stopped", "inactive"},
	} {
		want = strings.TrimSpace(want)
		h, bin := home(t)
		publishedAgent(t, h)
		unit(t, bin, c.active, "enabled")
		if c.status != "" {
			vm(bin, c.status)
		}
		code, out, errs := run("list")
		if code != 0 || errs != "" || !strings.Contains(out, "\njane   "+want+" ") {
			t.Errorf("%s: exit %d\n%s%s", want, code, out, errs)
		}
		if calls := msbCalls(bin); calls != "msb ls --format json\n" {
			t.Errorf("%s: msb calls:\n%s", want, calls)
		}
		if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err == nil {
			t.Errorf("%s: sudo was called", want)
		}
		if logs, _ := filepath.Glob(filepath.Join(h, ".local/state/troupe/*")); len(logs) != 0 {
			t.Errorf("%s: left %v", want, logs)
		}
	}
	h, bin := home(t)
	publishedAgent(t, h)
	os.WriteFile(filepath.Join(bin, "fail-ls"), nil, 0o644)
	if code, out, _ := run("list"); code != 0 || !strings.Contains(out, "\njane   unknown ") {
		t.Errorf("msb unreadable: exit %d\n%s", code, out)
	}
}

// A listing shows each agent's kit and sizes, and keeps an agent whose record cannot be read as a
// damaged row with the reason (it used to vanish); the listing itself still succeeded. A folder
// without a record is not an agent.
func TestListShowsSizesAndDamagedAgents(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	vm(bin, "Running")
	unit(t, bin, "active", "enabled")
	agents := filepath.Dir(folder)
	os.MkdirAll(filepath.Join(agents, "broken"), 0o700)
	os.WriteFile(filepath.Join(agents, "broken/agent.json"), []byte("{}"), 0o600)
	os.MkdirAll(filepath.Join(agents, "notes"), 0o700)
	code, out, errs := run("list")
	want := "AGENT   STATE    KIT           CPUS  MEMORY  DISK    DOCKER  CREATED\n" +
		"broken  damaged  agent.json: malformed\n" +
		"jane    running  hermes 1.2.0  4     6 GiB   50 GiB  10 GiB  2026-01-0"
	if code != 0 || errs != "" || !strings.HasPrefix(out, want) || strings.Contains(out, "notes") {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	code, out, _ = run("list", "--json")
	var listed []map[string]any
	if err := json.Unmarshal([]byte(out), &listed); err != nil || code != 0 || len(listed) != 2 {
		t.Fatalf("exit %d, %v\n%s", code, err, out)
	}
	if b := listed[0]; len(b) != 3 || b["name"] != "broken" || b["state"] != "damaged" || b["error"] != "agent.json: malformed" {
		t.Errorf("broken: %v", b)
	}
	j := listed[1]
	for key, value := range map[string]any{"name": "jane", "display_name": "Jane", "state": "running", "starts_at_boot": true,
		"kit": janeKit, "type": "hermes", "version": "1.2.0", "cpus": 4.0, "memory_gib": 6.0, "root_gib": 50.0, "docker_gib": 10.0,
		"created_at": "2026-01-02T03:04:05Z"} {
		if j[key] != value {
			t.Errorf("jane %s: %v", key, j[key])
		}
	}
	if len(j) != 12 {
		t.Errorf("jane: %v", j)
	}
}

// A machine without agents says so and how to make one; as JSON it is an empty list. msb is
// not asked.
func TestListOnAnEmptyMachine(t *testing.T) {
	_, bin := home(t)
	if code, out, _ := run("list"); code != 0 || out != "No agents yet. Create one with: troupe create\n" {
		t.Errorf("exit %d: %q", code, out)
	}
	if code, out, _ := run("list", "--json"); code != 0 || out != "[]\n" || msbCalls(bin) != "" {
		t.Errorf("exit %d: %q\n%s", code, out, msbCalls(bin))
	}
	if code, _, errs := run("list", "extra"); code != 2 || !strings.Contains(errs, "list takes no arguments") {
		t.Errorf("exit %d: %s", code, errs)
	}
}

// show adds what list has no room for: the Hermes version the kit ships, the services with keys
// and the kit's services without one. Its JSON keeps the keys scripts read (kit, base, folder,
// services).
func TestShow(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	vm(bin, "Stopped")
	unit(t, bin, "inactive", "disabled")
	code, out, errs := run("show", "jane")
	for _, want := range []string{"Name:      Jane (jane)\n", "State:     stopped\n", "Kit:       " + janeKit + " (ships Hermes 0.22.2)\n",
		"CPUs:      4\n", "Memory:    6 GiB\n", "Disk:      50 GiB root, 10 GiB Docker\n", "Services:  model, slack-bot\n",
		"No keys:   search\n", "Folder:    " + folder + "\n", "Kit files: " + filepath.Join(h, ".local/share/troupe/kits/hermes-1.2.0") + "\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if code != 0 || errs != "" || msbCalls(bin) != "msb ls --format json\n" {
		t.Fatalf("exit %d\n%s%s%s", code, out, errs, msbCalls(bin))
	}
	unit(t, bin, "active", "enabled")
	vm(bin, "Running")
	code, out, _ = run("show", "jane", "--json")
	var s map[string]any
	if err := json.Unmarshal([]byte(out), &s); err != nil || code != 0 {
		t.Fatalf("exit %d, %v\n%s", code, err, out)
	}
	for key, value := range map[string]any{"name": "jane", "state": "running", "starts_at_boot": true, "kit": janeKit,
		"hermes": "0.22.2", "base": filepath.Join(h, ".local/share/troupe/kits/hermes-1.2.0"), "folder": folder, "cpus": 4.0} {
		if s[key] != value {
			t.Errorf("%s: %v", key, s[key])
		}
	}
	if got, _ := json.Marshal([]any{s["services"], s["services_without_keys"]}); string(got) != `[["model","slack-bot"],["search"]]` {
		t.Errorf("services: %s", got)
	}
	if code, _, errs := run("show"); code != 2 || !strings.Contains(errs, "show takes one agent") {
		t.Errorf("exit %d: %s", code, errs)
	}
}

// An agent troupe does not know is answered with the agents there are, the damaged ones too; a
// damaged one with its reason, without the folder's path, whatever the reason is.
func TestAnUnknownAgentNamesTheAgentsThereAre(t *testing.T) {
	h, _ := home(t)
	if code, _, errs := run("show", "nobody"); code != 2 || errs != "troupe: no agent named nobody. There are no agents yet.\n" {
		t.Errorf("exit %d: %q", code, errs)
	}
	folder := publishedAgent(t, h)
	for _, command := range []string{"show", "restart"} {
		if code, _, errs := run(command, "nobody"); code != 2 || errs != "troupe: no agent named nobody. Agents: jane.\n" {
			t.Errorf("%s: exit %d: %q", command, code, errs)
		}
	}
	os.WriteFile(filepath.Join(folder, "agent.json"), []byte("{}"), 0o600)
	if code, _, errs := run("show", "jane"); code != 1 || errs != "troupe: jane is damaged: agent.json: malformed\n" {
		t.Errorf("exit %d: %q", code, errs)
	}
	if code, _, errs := run("show", "jan"); code != 2 || errs != "troupe: no agent named jan. Agents: jane.\n" {
		t.Errorf("exit %d: %q", code, errs)
	}
	os.Remove(filepath.Join(folder, "agent.json"))
	os.Mkdir(filepath.Join(folder, "agent.json"), 0o700)
	if code, _, errs := run("show", "jane"); code != 1 || strings.Contains(errs, h) || !strings.Contains(errs, "jane is damaged: ") {
		t.Errorf("exit %d: %q", code, errs)
	}
}

// The creation date is the owner's: in the zone of the timezone setting, not the host's.
func TestListDatesAreInTheOwnersZone(t *testing.T) {
	h, _ := home(t)
	publishedAgent(t, h) // created 2026-01-02T03:04:05Z
	for zone, want := range map[string]string{"America/Los_Angeles": "2026-01-01", "Asia/Tokyo": "2026-01-02"} {
		if code, _, errs := run("config", "set", "timezone", zone); code != 0 {
			t.Fatalf("config: %s", errs)
		}
		if _, out, _ := run("list"); !strings.HasSuffix(out, "  "+want+"\n") {
			t.Errorf("%s: %s", zone, out)
		}
	}
}
