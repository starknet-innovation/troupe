package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/starknet-innovation/troupe/internal/agent"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/secret"
)

// lifecycleAgentForTest is an agent that only prints, into a buffer.
func lifecycleAgentForTest(t *testing.T) (*agent.Agent, *bytes.Buffer) {
	var out bytes.Buffer
	return &agent.Agent{Name: "jane", Printer: &progress.Printer{Agent: "Jane", Out: &out, Err: &out, Now: time.Now}}, &out
}

func TestUpgradeStepFollowsTheVersionRule(t *testing.T) {
	for _, c := range []struct {
		latest, on string
		same       bool
		refused    string
	}{
		{"2.0.2", "2.0.2", true, ""},
		{"2.1.0", "2.0.2", false, ""},
		{"2.0.10", "2.0.9", false, ""},
		{"2.0.1", "2.0.2", false, "older than the agent's 2.0.2"},
		{"3.0.0", "2.0.2", false, "coder 3.0.0 is a new MAJOR version; recreate the agent instead (troupe delete jane, then troupe create coder)"},
	} {
		same, err := upgradeStep("coder", c.latest, c.on, "jane")
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%s from %s: %v", c.latest, c.on, err)
			}
			continue
		}
		if err != nil || same != c.same {
			t.Errorf("%s from %s: same %v, %v", c.latest, c.on, same, err)
		}
	}
}

func TestAnUpgradeKeepsTheSlackApp(t *testing.T) {
	old, next := t.TempDir(), t.TempDir()
	if err := sameSlackApp(old, next); err != nil {
		t.Fatalf("no Slack on either side: %v", err)
	}
	os.WriteFile(filepath.Join(old, "slack-app-manifest.json"), []byte(`{"a":1}`), 0o600)
	os.WriteFile(filepath.Join(next, "slack-app-manifest.json"), []byte(`{"a":1}`), 0o600)
	if err := sameSlackApp(old, next); err != nil {
		t.Fatalf("the same manifest: %v", err)
	}
	os.WriteFile(filepath.Join(next, "slack-app-manifest.json"), []byte(`{"a":2}`), 0o600)
	if err := sameSlackApp(old, next); err == nil || !strings.Contains(err.Error(), "Slack app manifest differs") {
		t.Fatalf("a changed manifest: %v", err)
	}
	os.Remove(filepath.Join(next, "slack-app-manifest.json"))
	if err := sameSlackApp(old, next); err == nil {
		t.Fatal("a manifest gone from the new version passed")
	}
}

// A Slack token the new version requires cannot be given in place: the upgrade is refused
// before anything is asked or stored. Any other required key is asked, stored and recorded.
func TestAnUpgradeAsksForANewRequiredKeyButNeverASlackToken(t *testing.T) {
	h, _ := home(t)
	folder := publishedAgent(t, h)
	fileTier(t, h)
	kit := filepath.Join(h, "kit")
	os.MkdirAll(kit, 0o700)
	asked := 0
	defer func(saved func(context.Context) func(string) ([]byte, error)) { readSecret = saved }(readSecret)
	readSecret = func(context.Context) func(string) ([]byte, error) {
		return func(string) ([]byte, error) { asked++; return []byte("a-test-value"), nil }
	}
	current := record(t, folder)
	a, out := lifecycleAgentForTest(t)
	e := env{ctx: context.Background(), out: out, err: out}

	os.WriteFile(filepath.Join(kit, "services.json"), []byte(`{"services":[
 {"name":"search","prompt":"Search key","required":true,"env":"SEARCH_API_KEY","hosts":["search.example.com"]},
 {"name":"slack-app","prompt":"App token","required":true,"slack":true,"env":"SLACK_APP_TOKEN","hosts":["slack.com"]}]}`), 0o600)
	_, err := upgradeKeys(e, a, kit, "jane", registry.Record{Services: []string{"search"}})
	if err == nil || !strings.Contains(err.Error(), "requires a slack-app key") || asked != 0 {
		t.Fatalf("asked %d, err %v", asked, err)
	}

	// The services the agent has are not asked again.
	os.WriteFile(filepath.Join(kit, "services.json"), []byte(`{"services":[
 {"name":"model","prompt":"Model key","required":true,"env":"MODEL_API_KEY","hosts":["api.example.com"]},
 {"name":"search","prompt":"Search key","required":true,"env":"SEARCH_API_KEY","hosts":["search.example.com"]},
 {"name":"extra","prompt":"Extra key","env":"EXTRA_API_KEY","hosts":["extra.example.com"]}]}`), 0o600)
	added, err := upgradeKeys(e, a, kit, "jane", current)
	if err != nil || asked != 1 || strings.Join(added, ",") != "search" {
		t.Fatalf("asked %d, added %v, err %v\n%s", asked, added, err, out)
	}
	if info, err := os.Stat(filepath.Join(h, ".local/state/credentials/jane/search.key")); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("the key: %v", err)
	}
}

// A move left partway is resumed by upgrade itself, on the version it pinned: no registry is
// asked for a newer one, and the record keeps its pin.
func TestUpgradeResumesAnOpenMoveBeforeLookingForAVersion(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	before := record(t, folder)
	os.MkdirAll(filepath.Join(h, ".local/state/sandbox-replacements/jane/current"), 0o700)
	code, out, errs := run("upgrade", "jane")
	if !strings.Contains(out+errs, "Resuming the move that stopped partway") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err != nil {
		t.Fatal("a resumed move did not ask for sudo")
	}
	if _, err := os.Stat(filepath.Join(bin, "calls")); err == nil {
		t.Fatal("a resumed move asked the registry")
	}
	if after := record(t, folder); after.Reference != before.Reference || after.Version != before.Version {
		t.Fatalf("the pin changed: %+v", after)
	}
	if code, out, _ := run("upgrade", "--help"); code != 0 || !strings.Contains(out, "troupe upgrade AGENT [flags]") || !strings.Contains(out, "  --force ") {
		t.Fatalf("help: exit %d: %s", code, out)
	}
}

// newerKit is hermes 1.3.0, which requires two services 1.2.0 does not declare as such, already
// read from the registry that the fake docker answers for.
func newerKit(t *testing.T, h, bin string) (reference string) {
	t.Helper()
	reference = strings.Replace(janeKit, "1.2.0", "1.3.0", 1)
	kit := filepath.Join(h, ".local/share/troupe/kits/hermes-1.3.0")
	for name, text := range map[string]string{
		"kit.json":                       `{"reference":"` + reference + `","type":"hermes","version":"1.3.0","hermes":"0.22.2","format":2}`,
		"files/home/.hermes/config.yaml": "x\n",
		"services.json": `{"services":[
 {"name":"model","prompt":"Model key","required":true,"env":"MODEL_API_KEY","hosts":["api.example.com"]},
 {"name":"slack-bot","prompt":"Bot token","required":true,"slack":true,"env":"SLACK_BOT_TOKEN","hosts":["slack.com","files.slack.com"]},
 {"name":"maps","prompt":"Maps key","required":true,"env":"MAPS_API_KEY","hosts":["maps.example.com"]},
 {"name":"mail","prompt":"Mail key","required":true,"env":"MAIL_API_KEY","hosts":["mail.example.com"]}]}`,
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(kit, name)), 0o700)
		os.WriteFile(filepath.Join(kit, name), []byte(text), 0o600)
	}
	os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"docker $*\" >> \""+bin+"/calls\"\n"+
		"[ \"$1\" = image ] && echo 1.3.0 0.22.2\nexit 0\n"), 0o755)
	return reference
}

// However an upgrade that asked for new keys ends before its move began, the agent's record is
// the one from before: never a service its pinned kit lacks, which every later command refuses.
func TestAnUpgradeThatNeverMovedLeavesTheRecordAsItWas(t *testing.T) {
	for title, c := range map[string]struct {
		second error // what the second key's prompt ends with
		want   string
	}{
		"a Ctrl+C at the second key":   {secret.ErrInterrupted, "Interrupted"},
		"the move refuses to begin":    {nil, "units_not_installed"},
		"the second key is not stored": {errors.New("no terminal"), "no terminal"},
	} {
		t.Run(title, func(t *testing.T) {
			h, bin := home(t)
			folder := publishedAgent(t, h)
			fileTier(t, h, "model", "slack-bot")
			newerKit(t, h, bin)
			janeVM(t, bin)
			// sudo, which the move asks as it begins, keeps the record as it was then.
			os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\ncp '"+folder+"/agent.json' '"+bin+"/agent.json'\n"), 0o755)
			before := record(t, folder)
			asked := 0
			defer func(saved func(context.Context) func(string) ([]byte, error)) { readSecret = saved }(readSecret)
			readSecret = func(context.Context) func(string) ([]byte, error) {
				return func(string) ([]byte, error) {
					if asked++; asked == 2 && c.second != nil {
						return nil, c.second
					}
					return []byte("a-test-value"), nil
				}
			}
			code, out, errs := run("upgrade", "jane", "--force")
			if code == 0 || asked != 2 || !strings.Contains(out+errs, c.want) {
				t.Fatalf("exit %d, asked %d: %s%s", code, asked, out, errs)
			}
			if after := record(t, folder); !reflect.DeepEqual(after, before) {
				t.Fatalf("the record changed: %+v", after)
			}
			if _, _, errs := run("secret", "check", "jane"); strings.Contains(errs, "declares no service") {
				t.Fatalf("the agent is unusable: %s", errs)
			}
			if upgradeMark("jane") != "" {
				t.Fatal("the upgrade's mark stayed")
			}
			// The move itself had the new version and both its services.
			if moved := record(t, bin); c.second == nil && (moved.Version != "1.3.0" || strings.Join(moved.Services, ",") != "model,slack-bot,maps,mail") {
				t.Fatalf("the move ran with %+v", moved)
			}
		})
	}
}

// An upgrade killed between its pin and its move is on the new version in its record only: the
// next run moves it, and does not take it for an agent already on the latest.
func TestAnUpgradeKilledAfterItsPinStillMoves(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	reference := newerKit(t, h, bin)
	rec := record(t, folder)
	rec.Reference, rec.Version = reference, "1.3.0"
	registry.WriteRecord(folder, rec)
	// The mark of an upgrade to another version, which was never pinned, resumes nothing.
	markUpgrade("jane", markMove("registry.example/kits/hermes:9.9.9"))
	if _, out, _ := run("upgrade", "jane", "--force"); strings.Contains(out, "Resuming") || !strings.Contains(out, "already on hermes 1.3.0") {
		t.Fatalf("a stale mark: %s", out)
	}
	markUpgrade("jane", markMove(reference))
	if _, out, errs := run("upgrade", "jane", "--force"); !strings.Contains(out, "Resuming the move that stopped partway") || !strings.Contains(out, "Moving Jane into a new VM") {
		t.Fatalf("%s%s", out, errs)
	}
	if upgradeMark("jane") != markMove(reference) {
		t.Fatal("a move that failed again lost its mark")
	}
}

// On the latest version already, an upgrade leaves the agent's skills alone; only an upgrade
// that stopped before its seed step goes on to the seeds, and keeps its mark until they match.
func TestAnUpgradeOnTheLatestVersionLeavesTheAgent(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	rec := record(t, folder)
	rec.Reference, rec.Version = newerKit(t, h, bin), "1.3.0"
	registry.WriteRecord(folder, rec)
	if code, out, errs := run("upgrade", "jane", "--force"); code != 0 || !strings.Contains(out, "already on hermes 1.3.0") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	markUpgrade("jane", markSeeds)
	if code, out, _ := run("upgrade", "jane", "--force"); code == 0 || !strings.Contains(out, "already on hermes 1.3.0") || upgradeMark("jane") != markSeeds {
		t.Fatalf("a pending seed step: exit %d, mark %q: %s", code, upgradeMark("jane"), out)
	}
}

// rebuild is the same move on the version the agent has: no registry is asked, its lines say
// rebuild, and its help says what does not survive.
func TestRebuildMovesOnThePinnedVersion(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	fileTier(t, h, "model", "slack-bot")
	before := record(t, folder)
	janeVM(t, bin)
	code, out, errs := run("rebuild", "jane", "--force")
	if code != 1 || !strings.Contains(out, "Jane rebuild: started. Moving Jane into a new VM with its state") || !strings.Contains(out+errs, "units_not_installed") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(bin, "calls")); err == nil {
		t.Fatal("a rebuild asked the registry")
	}
	if !reflect.DeepEqual(record(t, folder), before) {
		t.Fatal("the record changed")
	}
	if code, _, errs := run("rebuild", "nobody"); code != 2 || !strings.Contains(errs, "nobody") {
		t.Fatalf("an unknown agent: exit %d: %s", code, errs)
	}
	for _, command := range []string{"rebuild", "upgrade"} {
		if _, out, _ := run(command, "--help"); !strings.Contains(strings.Join(strings.Fields(out), " "), "the Docker disk and the rest of the root disk start empty") {
			t.Fatalf("%s does not say what it loses: %s", command, out)
		}
	}
}
