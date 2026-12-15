package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/guard"
)

// fileTier gives jane the plain-file key tier, which needs neither sudo nor systemd-creds, and
// stores a key for each named service.
func fileTier(t *testing.T, h string, services ...string) string {
	t.Helper()
	keys := filepath.Join(h, ".local/state/credentials/jane")
	if err := os.MkdirAll(keys, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(keys, "tier"), []byte("file\n"), 0o600)
	for _, name := range services {
		os.WriteFile(filepath.Join(keys, name+".key"), []byte("a-test-value"), 0o400)
	}
	return keys
}

// secret check compares three things: the store, the agent's services and what msb holds for
// its VM. Each difference is its own failed line; only all in agreement exits 0.
func TestSecretCheckComparesTheStoreWithTheVM(t *testing.T) {
	const model, bot = "MODEL_API_KEY@api.example.com", "SLACK_BOT_TOKEN@slack.com,files.slack.com"
	for name, c := range map[string]struct {
		declared []string
		code     int
		want     []string
	}{
		"stored and declared": {[]string{model, bot}, 0, []string{
			"secret model: ok. Stored, readable, declared to the VM for its hosts", "secret slack-bot: ok. Stored, readable, declared to the VM for its hosts"}},
		"hosts in another order": {[]string{model, "SLACK_BOT_TOKEN@files.slack.com,slack.com"}, 0, []string{
			"secret slack-bot: ok. Stored, readable, declared to the VM for its hosts"}},
		"not declared to the VM": {[]string{model}, 1, []string{
			"secret model: ok. Stored, readable, declared to the VM for its hosts", "secret slack-bot: FAILED. not_declared_to_the_vm."}},
		"declared for other hosts": {[]string{model, "SLACK_BOT_TOKEN@slack.com,elsewhere.example.com"}, 1, []string{
			"secret slack-bot: FAILED. declared_for_other_hosts."}},
		"declared for fewer hosts": {[]string{model, "SLACK_BOT_TOKEN@slack.com"}, 1, []string{
			"secret slack-bot: FAILED. declared_for_other_hosts."}},
		"a variable no service names": {[]string{model, bot, "SEARCH_API_KEY@search.example.com"}, 1, []string{
			"secret model: ok. Stored, readable, declared to the VM for its hosts", "secret SEARCH_API_KEY: FAILED. declared_to_the_vm_without_a_service."}},
	} {
		h, bin := home(t)
		publishedAgent(t, h)
		fileTier(t, h, "model", "slack-bot")
		janeVM(t, bin, c.declared...)
		code, out, errs := run("secret", "check", "jane")
		if code != c.code {
			t.Errorf("%s: exit %d\n%s%s", name, code, out, errs)
		}
		for _, want := range c.want {
			if !strings.Contains(out+errs, want) {
				t.Errorf("%s: no %q in\n%s%s", name, want, out, errs)
			}
		}
		if strings.Contains(msbCalls(bin), "modify") || strings.Contains(out+errs, "a-test-value") {
			t.Errorf("%s: a check changed the VM or showed a key:\n%s", name, msbCalls(bin))
		}
	}
}

// Before the VM exists only the store is checked; a key missing from it fails either way.
func TestSecretCheckBeforeTheVMExists(t *testing.T) {
	h, _ := home(t)
	publishedAgent(t, h)
	keys := fileTier(t, h, "model", "slack-bot")
	code, out, errs := run("secret", "check", "jane")
	if code != 0 || strings.Count(out, "Stored, readable; the VM does not exist yet") != 2 {
		t.Fatalf("exit %d\n%s%s", code, out, errs)
	}
	os.Remove(filepath.Join(keys, "model.key"))
	code, out, errs = run("secret", "check", "jane")
	if code != 1 || !strings.Contains(out+errs, "secret model: FAILED. missing.") || !strings.Contains(out, "secret slack-bot: ok. Stored, readable; the VM does not exist yet") {
		t.Fatalf("a missing key: exit %d\n%s%s", code, out, errs)
	}
}

// secret set takes a service the agent's kit declares and the agent has no key for yet: the
// agent's record gains it only once its key is stored. A name the kit does not declare is
// refused before sudo or the key are asked.
func TestSecretSetAddsAServiceTheKitDeclares(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	keys := fileTier(t, h, "model", "slack-bot")
	defer func(saved func(context.Context) func(string) ([]byte, error)) { readSecret = saved }(readSecret)
	asked, value := 0, ""
	var recordedWhenAsked []string
	readSecret = func(context.Context) func(string) ([]byte, error) {
		return func(string) ([]byte, error) {
			asked++
			recordedWhenAsked = record(t, folder).Services
			return []byte(value), nil
		}
	}

	if code, _, errs := run("secret", "set", "jane", "other"); code != 1 || !strings.Contains(errs, "jane's kit declares no service named other") || asked != 0 {
		t.Fatalf("an undeclared service: exit %d, asked %d: %s", code, asked, errs)
	}
	if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err == nil {
		t.Fatal("asked for sudo for a service the kit does not declare")
	}

	// A key that is not stored (an empty answer) leaves the record as it was.
	code, out, errs := run("secret", "set", "jane", "search")
	if code != 1 || asked != 1 || !strings.Contains(out+errs, "empty_input") || strings.Join(record(t, folder).Services, ",") != "model,slack-bot" {
		t.Fatalf("an empty key: exit %d, asked %d\n%s%s", code, asked, out, errs)
	}

	value = "a-test-value"
	code, out, errs = run("secret", "set", "jane", "search")
	if code != 0 || asked != 2 || !strings.Contains(out, "secret search: ok. Stored.") || !strings.Contains(out, "does not exist yet") {
		t.Fatalf("exit %d, asked %d\n%s%s", code, asked, out, errs)
	}
	if strings.Join(recordedWhenAsked, ",") != "model,slack-bot" {
		t.Fatalf("recorded before the key was stored: %v", recordedWhenAsked)
	}
	if got := strings.Join(record(t, folder).Services, ","); got != "model,slack-bot,search" {
		t.Fatalf("recorded %s", got)
	}
	if info, err := os.Stat(filepath.Join(keys, "search.key")); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("the key: %v", err)
	}
	if strings.Contains(out+errs, value) {
		t.Fatal("the key was shown")
	}

	// Rotating a key the agent has records nothing twice.
	if code, out, errs := run("secret", "set", "jane", "search"); code != 0 || strings.Join(record(t, folder).Services, ",") != "model,slack-bot,search" {
		t.Fatalf("a rotation: exit %d\n%s%s", code, out, errs)
	}
}

// With a run that stopped partway open, a key the agent has can be rotated, which is how a run
// that stopped on it is finished; a new service is refused before its key is asked.
func TestSecretSetWithAnUnfinishedRun(t *testing.T) {
	h, _ := home(t)
	folder := publishedAgent(t, h)
	fileTier(t, h, "model", "slack-bot")
	if err := os.MkdirAll(filepath.Join(h, ".local/state/sandbox-replacements/jane/current"), 0o700); err != nil {
		t.Fatal(err)
	}
	defer func(saved func(context.Context) func(string) ([]byte, error)) { readSecret = saved }(readSecret)
	asked := 0
	readSecret = func(context.Context) func(string) ([]byte, error) {
		return func(string) ([]byte, error) { asked++; return []byte("a-new-value"), nil }
	}
	if code, _, errs := run("secret", "set", "jane", "search"); code != 1 || asked != 0 || !strings.Contains(errs, "stopped partway; finish it first") {
		t.Fatalf("a new service: exit %d, asked %d: %s", code, asked, errs)
	}
	if code, out, errs := run("secret", "set", "jane", "model"); code != 0 || asked != 1 || !strings.Contains(out, "secret model: ok. Stored.") {
		t.Fatalf("a rotation: exit %d, asked %d\n%s%s", code, asked, out, errs)
	}
	if got := strings.Join(record(t, folder).Services, ","); got != "model,slack-bot" {
		t.Fatalf("recorded %s", got)
	}
	// While that run is at work nothing is asked or stored.
	lock, err := guard.AcquireFile(filepath.Join(h, ".local/state/sandbox-replacements/jane/maintenance.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if code, _, errs := run("secret", "set", "jane", "model"); code != 1 || asked != 1 || !strings.Contains(errs, "nothing changed") {
		t.Fatalf("a busy agent: exit %d, asked %d: %s", code, asked, errs)
	}
}
