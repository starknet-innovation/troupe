package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/doctor"
	"github.com/starknet-innovation/troupe/internal/published"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/secret"
)

func TestCreateArguments(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"no --name":            {[]string{"create", "coder"}, "give the new agent a name with --name"},
		"sizes without --name": {[]string{"create", "coder", "--cpu", "2"}, "give the new agent a name with --name"},
		"no type":              {[]string{"create", "--name", "jane"}, "name one agent type"},
		"two types":            {[]string{"create", "coder", "hermes", "--name", "jane"}, "name one agent type"},
		"a name without an ID": {[]string{"create", "hermes", "--name", "!!!"}, "at least one Latin letter or digit"},
		"a name too long":      {[]string{"create", "hermes", "--name", strings.Repeat("a", 36)}, "longer than 35 characters"},
		"a malformed type":     {[]string{"create", "../hermes", "--name", "jane"}, "TYPE is a kit's name in the registry"},
		"a type with capitals": {[]string{"create", "Hermes", "--name", "jane"}, "TYPE is a kit's name in the registry"},
		"a type ending badly":  {[]string{"create", "hermes-", "--name", "jane"}, "TYPE is a kit's name in the registry"},
		"a negative size":      {[]string{"create", "hermes", "--name", "jane", "--memory", "-1"}, "a whole number or max"},
		"a size not a number":  {[]string{"create", "hermes", "--name", "jane", "--docker", "lots"}, "a whole number or max"},
		"a Lab's name":         {[]string{"create", "hermes", "--name", "hermes-lab"}, "a Lab's"},
		"a reserved name":      {[]string{"create", "hermes", "--name", "collector"}, "troupe reserves"},
	} {
		t.Run(name, func(t *testing.T) {
			if code, _, errs := run(c.args...); code != 2 || !strings.Contains(errs, c.want) {
				t.Fatalf("exit %d: %s", code, errs)
			}
		})
	}
}

// home isolates every folder a command reads and puts fakes first on PATH: a docker that
// records its calls and fails, a sudo that records and passes, a systemctl that says every unit
// is inactive, and an msb that records its calls and answers ls from ls.json (no VM without
// it) and inspect NAME from inspect-NAME.json (failing without it); a file fail-COMMAND makes
// that msb command fail.
func home(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local/share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local/state"))
	// msb's home is then HOME/.troupe/msb: never the machine's, and never a scratch one.
	t.Setenv("TROUPE_MSB_HOME", "")
	t.Chdir(home)
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"docker $*\" >> \""+bin+"/calls\"\nexit 1\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\necho \"sudo $*\" >> \""+bin+"/sudo-calls\"\nexit 0\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho inactive\nexit 3\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "msb"), []byte("#!/bin/sh\nd=\""+bin+"\"\necho \"msb $*\" >> \"$d/msb-calls\"\n"+
		"[ -e \"$d/fail-$1\" ] && exit 1\n"+
		"case \"$1\" in\n  ls) cat \"$d/ls.json\" 2>/dev/null || echo '[]' ;;\n"+
		"  inspect) cat \"$d/inspect-$2.json\" 2>/dev/null || exit 1 ;;\n"+
		"  metrics) cat \"$d/metrics.json\" 2>/dev/null || echo '[]' ;;\nesac\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("TROUPE_MSB", filepath.Join(bin, "msb"))
	// The machine is ready, unless a test says otherwise.
	saved := machineCheck
	machineCheck = func() []doctor.Line { return nil }
	t.Cleanup(func() { machineCheck = saved })
	// And it has a TPM, unless a test says otherwise.
	savedTier := keyTier
	keyTier = func() secret.Tier { return secret.TPM }
	t.Cleanup(func() { keyTier = savedTier })
	return home, bin
}

// msbCalls is what the fake msb was asked.
func msbCalls(bin string) string {
	data, _ := os.ReadFile(filepath.Join(bin, "msb-calls"))
	return string(data)
}

// Every cli test reads an empty data folder, never the machine's published agents.
func TestMain(m *testing.M) {
	data, err := os.MkdirTemp("", "troupe-cli-data-")
	if err != nil {
		panic(err)
	}
	os.Setenv("XDG_DATA_HOME", data)
	code := m.Run()
	os.RemoveAll(data)
	os.Exit(code)
}

// sudo is the first thing create asks for, before any docker call or other prompt.
func TestCreateAsksForSudoFirst(t *testing.T) {
	_, bin := home(t)
	os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	code, _, errs := run("create", "hermes", "--name", "jane")
	if code != 1 || !strings.Contains(errs, "sudo_required") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(bin, "calls")); err == nil {
		t.Fatal("docker ran before sudo")
	}
}

func TestAResumedCreateKeepsItsSizes(t *testing.T) {
	h, bin := home(t)
	folder := filepath.Join(h, ".local/share/troupe/agents/jane")
	os.MkdirAll(folder, 0o700)
	if err := registry.WriteRecord(folder, registry.Record{Reference: "registry.example/kits/hermes:1.2.0", Type: "hermes", Version: "1.2.0",
		DisplayName: "jane", CPUs: 4, MemoryGiB: 6, RootGiB: 50}); err != nil {
		t.Fatal(err)
	}
	code, _, errs := run("create", "hermes", "--name", "jane", "--memory", "12")
	if code != 1 || !strings.Contains(errs, "keeps the sizes, SOUL and picture it began with") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if code, _, errs := run("create", "coder", "--name", "jane"); code != 1 || !strings.Contains(errs, "is a hermes agent, not coder") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(bin, "calls")); err == nil {
		t.Fatal("docker ran")
	}
}

// An agent's unit starts its VM from troupe's own microsandbox home: with a scratch one set,
// every command that acts on an agent is refused before it asks or changes anything. A delete
// would otherwise find no VM and report the agent gone while it runs.
func TestAScratchMicrosandboxHomeIsRefusedByEveryCommandOnAnAgent(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	t.Setenv("TROUPE_MSB_HOME", t.TempDir())
	for _, args := range [][]string{{"create", "hermes", "--name", "joan"}, {"start", "jane"}, {"stop", "jane"}, {"restart", "jane"}, {"drain", "jane"},
		{"reset", "jane", "--yes"}, {"resize", "jane", "--cpu", "2"}, {"secret", "set", "jane", "model"}, {"upgrade", "jane"},
		{"rebuild", "jane"}, {"delete", "jane"}, {"chat", "jane"}, {"whatsapp", "link", "jane"}} {
		if code, _, errs := run(args...); code != 2 || !strings.Contains(errs, "unset TROUPE_MSB_HOME") {
			t.Fatalf("%v: exit %d: %s", args, code, errs)
		}
	}
	if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err == nil || msbCalls(bin) != "" || !exists(folder) {
		t.Fatal("a refused command asked for sudo or acted")
	}
	// Help still answers, and the unit's own command (which the live test runs) is not refused.
	if code, _, _ := run("start", "--help"); code != 0 {
		t.Fatal("help was refused")
	}
	if _, _, errs := run("vm", "stop", "jane"); strings.Contains(errs, "unset TROUPE_MSB_HOME") {
		t.Fatal("the unit's stop was refused")
	}
}

// A VM of the new agent's name, whoever made it, stops the creation before any kit is read.
func TestCreateRefusesANameAVMHas(t *testing.T) {
	h, bin := home(t)
	os.WriteFile(filepath.Join(bin, "ls.json"), []byte(`[{"name":"jane","created_at":"2026-01-02T03:04:05Z","status":"Stopped"}]`), 0o644)
	code, out, errs := run("create", "hermes", "--name", "jane")
	if code != 1 || !strings.Contains(out+errs, "a VM named jane already exists") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(bin, "calls")); err == nil {
		t.Fatal("docker ran")
	}
	if _, err := os.Stat(filepath.Join(h, ".local/state/credentials/jane")); err == nil {
		t.Fatal("the refused name was claimed")
	}
}

// A name any agent has, had, or holds keys for on this machine is refused before anything is
// pulled or asked.
func TestCreateRefusesANameInUse(t *testing.T) {
	for name, plant := range map[string]string{
		"receipts remain": ".local/state/sandbox-replacements/jane/reseed/completed/x",
		"keys remain":     ".local/state/credentials/jane/model.cred",
	} {
		t.Run(name, func(t *testing.T) {
			home, bin := home(t)
			os.MkdirAll(filepath.Dir(filepath.Join(home, plant)), 0o700)
			os.WriteFile(filepath.Join(home, plant), []byte("x"), 0o600)
			code, _, errs := run("create", "hermes", "--name", "jane")
			if code != 1 || !strings.Contains(errs, "existed on this machine before") {
				t.Fatalf("exit %d: %s", code, errs)
			}
			if _, err := os.Stat(filepath.Join(bin, "calls")); err == nil {
				t.Fatal("docker ran")
			}
			if _, err := os.Stat(filepath.Join(home, plant)); err != nil {
				t.Fatal("a refused create removed what it found")
			}
		})
	}
}

func TestDeleteRefusesWhatTroupeDoesNotOwn(t *testing.T) {
	h, bin := home(t)
	// Another tool keeps its keys where troupe keeps an agent's; they are not troupe's record.
	os.MkdirAll(filepath.Join(h, ".local/state/credentials/keys-only"), 0o700)
	for name, c := range map[string]struct {
		args []string
		code int
		want string
	}{
		"a Lab":                    {[]string{"delete", "hermes-lab"}, 2, "is a Lab"},
		"a malformed name":         {[]string{"delete", "../x"}, 2, "malformed agent name"},
		"no record of it":          {[]string{"delete", "other-tool"}, 1, "troupe has no agent named other-tool"},
		"only another tool's keys": {[]string{"delete", "keys-only"}, 1, "troupe has no agent named keys-only"},
		"a reserved name":          {[]string{"delete", "collector"}, 1, "troupe has no agent named collector"},
	} {
		t.Run(name, func(t *testing.T) {
			if code, _, errs := run(c.args...); code != c.code || !strings.Contains(errs, c.want) {
				t.Fatalf("exit %d: %s", code, errs)
			}
		})
	}
	_ = bin
	if _, err := os.Stat(filepath.Join(h, ".local/state/credentials/keys-only")); err != nil {
		t.Fatal("removed another tool's keys")
	}
}

// The confirmation is the name people read, quoted, as the agent was created. Only that exact
// name goes on to the deletion.
func TestDeleteAsksForTheNameAsShown(t *testing.T) {
	h, bin := home(t)
	// The accepted name goes on to the deletion, which reaches only the fakes: msb lists the
	// agent's VM and refuses to remove it.
	os.WriteFile(filepath.Join(bin, "ls.json"), []byte(`[{"name":"mr-doyle","created_at":"2026-01-02T03:04:05Z","status":"Stopped"}]`), 0o644)
	os.WriteFile(filepath.Join(bin, "fail-remove"), nil, 0o644)
	folder := filepath.Join(h, ".local/share/troupe/agents/mr-doyle")
	os.MkdirAll(folder, 0o700)
	if err := registry.WriteRecord(folder, registry.Record{Reference: "registry.example/kits/coder:2.0.1", Type: "coder", Version: "2.0.1",
		DisplayName: "Mr. Doyle", CPUs: 4, MemoryGiB: 6, RootGiB: 50}); err != nil {
		t.Fatal(err)
	}
	defer func(saved func(context.Context, string) (string, error)) { readLine = saved }(readLine)
	for _, c := range []struct{ typed, refused string }{{"mr-doyle", "troupe: Mr. Doyle was not deleted"}, {"Mr. Doyle", ""}} {
		var asked string
		readLine = func(_ context.Context, prompt string) (string, error) { asked = prompt; return c.typed, nil }
		_, out, errs := run("delete", "mr-doyle")
		if want := `Deleting Mr. Doyle removes its VM, memory, keys and records for good. Type "Mr. Doyle" to delete it: `; asked != want {
			t.Fatalf("asked %q", asked)
		}
		if c.refused != "" && (!strings.Contains(errs, c.refused) || msbCalls(bin) != "") {
			t.Fatalf("typed %q: %s\n%s", c.typed, errs, msbCalls(bin))
		}
		// The accepted name reached the deletion, which stopped where the fake msb refused.
		if c.refused == "" && (strings.Contains(errs, "was not deleted") || !strings.Contains(msbCalls(bin), "msb remove --force mr-doyle") ||
			!strings.Contains(out+errs, "vm_remove_failed")) {
			t.Fatalf("the name as shown did not start the deletion: %s%s\n%s", out, errs, msbCalls(bin))
		}
	}
	if _, err := os.Stat(folder); err != nil {
		t.Fatal("a deletion that failed removed the agent's folder")
	}
}

func TestResetAndChatNeedAKnownAgent(t *testing.T) {
	home(t)
	for _, args := range [][]string{{"reset", "nobody"}, {"chat", "nobody"}, {"whatsapp", "link", "nobody"}} {
		if code, _, errs := run(args...); code == 0 || !strings.Contains(errs, "nobody") {
			t.Fatalf("%v: exit %d: %s", args, code, errs)
		}
	}
}

const janeKit = "registry.example/kits/hermes:1.2.0"

// publishedAgent writes troupe's data folder for the agent jane (hermes 1.2.0, 4 CPUs, 6 GiB,
// a 50 GiB root disk and a 10 GiB Docker disk) on a kept kit that declares three services, of
// which jane has keys for model and slack-bot.
func publishedAgent(t *testing.T, h string) string {
	t.Helper()
	data := filepath.Join(h, ".local/share/troupe")
	kit := filepath.Join(data, "kits", "hermes-1.2.0")
	folder := filepath.Join(data, "agents/jane")
	for name, text := range map[string]string{
		filepath.Join(kit, "kit.json"):                       `{"reference":"` + janeKit + `","type":"hermes","version":"1.2.0","hermes":"0.22.2","format":2}`,
		filepath.Join(kit, "files/home/.hermes/config.yaml"): "x\n",
		filepath.Join(kit, "services.json"): `{"services":[
 {"name":"model","prompt":"Model key","required":true,"env":"MODEL_API_KEY","hosts":["api.example.com"]},
 {"name":"slack-bot","prompt":"Bot token","required":true,"slack":true,"env":"SLACK_BOT_TOKEN","hosts":["slack.com","files.slack.com"]},
 {"name":"search","prompt":"Search key","env":"SEARCH_API_KEY","hosts":["search.example.com"]}]}`,
		filepath.Join(folder, "files/home/.hermes/.env"): "# x\n",
	} {
		os.MkdirAll(filepath.Dir(name), 0o700)
		os.WriteFile(name, []byte(text), 0o600)
	}
	if err := registry.WriteRecord(folder, registry.Record{Reference: janeKit, Type: "hermes", Version: "1.2.0", CreatedAt: "2026-01-02T03:04:05Z",
		DisplayName: "Jane", CPUs: 4, MemoryGiB: 6, RootGiB: 50, DockerGiB: 10, Services: []string{"model", "slack-bot"}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(h, ".local/share"))
	return folder
}

// janeVM makes the fake msb list jane's VM, stopped, declaring the given secrets (VAR@HOST,HOST).
func janeVM(t *testing.T, bin string, secrets ...string) {
	t.Helper()
	var declared []string
	for _, s := range secrets {
		variable, hosts, _ := strings.Cut(s, "@")
		var exact []string
		for _, host := range strings.Split(hosts, ",") {
			exact = append(exact, `{"exact":"`+host+`"}`)
		}
		declared = append(declared, `{"env_var":"`+variable+`","allowed_hosts":[`+strings.Join(exact, ",")+`]}`)
	}
	os.WriteFile(filepath.Join(bin, "ls.json"), []byte(`[{"name":"jane","created_at":"2026-01-02T03:04:05Z","status":"Stopped"}]`), 0o644)
	os.WriteFile(filepath.Join(bin, "inspect-jane.json"), []byte(`{"config":{"resources":{"cpus":4,"memory_mib":6144},"network":{"secrets":{"secrets":[`+
		strings.Join(declared, ",")+`]}}}}`), 0o644)
}

func record(t *testing.T, folder string) registry.Record {
	t.Helper()
	rec, err := registry.ReadRecord(folder)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// A resize that cannot be done is refused before sudo, msb or the record are touched.
func TestResizeRefusals(t *testing.T) {
	h, bin := home(t)
	folder := publishedAgent(t, h)
	before := record(t, folder)
	for name, c := range map[string]struct {
		args []string
		code int
		want string
	}{
		"no size":             {[]string{"resize", "jane"}, 2, "at least one new size"},
		"the Docker disk":     {[]string{"resize", "jane", "--docker", "20"}, 2, "flag provided but not defined: -docker"},
		"a smaller root disk": {[]string{"resize", "jane", "--storage", "40"}, 1, "the root disk can only grow: jane has 50 GiB"},
		"an absurd size":      {[]string{"resize", "jane", "--memory", "9223372036854775807"}, 2, "at most"},
		"an unknown agent":    {[]string{"resize", "nobody", "--memory", "8"}, 2, "nobody"},
	} {
		if code, _, errs := run(c.args...); code != c.code || !strings.Contains(errs, c.want) {
			t.Errorf("%s: exit %d: %s", name, code, errs)
		}
	}
	for _, open := range []string{"current", "reseed/current"} {
		dir := filepath.Join(h, ".local/state/sandbox-replacements/jane", open)
		os.MkdirAll(dir, 0o700)
		if code, _, errs := run("resize", "jane", "--memory", "8"); code != 1 || !strings.Contains(errs, "stopped partway; finish it first") {
			t.Fatalf("%s: exit %d: %s", open, code, errs)
		}
		os.RemoveAll(filepath.Join(h, ".local/state/sandbox-replacements"))
	}
	if after := record(t, folder); after.CPUs != before.CPUs || after.MemoryGiB != before.MemoryGiB || after.RootGiB != before.RootGiB {
		t.Fatalf("a refused resize changed the record: %+v", after)
	}
	if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err == nil || strings.Contains(msbCalls(bin), "modify") {
		t.Fatalf("a refused resize asked for sudo or changed the VM:\n%s", msbCalls(bin))
	}
}

// The sizes the agent already has are no resize: nothing stops, nothing is asked.
func TestResizeToTheSameSizesDoesNothing(t *testing.T) {
	h, bin := home(t)
	publishedAgent(t, h)
	janeVM(t, bin)
	code, out, errs := run("resize", "jane", "--cpu", "4", "--memory", "6", "--storage", "50")
	if code != 0 || !strings.Contains(out, "already has these sizes: 4 CPUs, 6 GiB memory, 50 GiB root disk, 10 GiB Docker disk") {
		t.Fatalf("exit %d: %s%s", code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err == nil || msbCalls(bin) != "" {
		t.Fatalf("asked for sudo or called msb:\n%s", msbCalls(bin))
	}
}

// reset asks before it erases anything; --yes answers for a script, and --check never asks.
// --force alone still asks: it only confirms the machine's budget.
func TestResetAsksUnlessForcedOrChecking(t *testing.T) {
	h, bin := home(t)
	publishedAgent(t, h)
	asked := 0
	defer func(saved func(context.Context, string) (string, error)) { readLine = saved }(readLine)
	readLine = func(context.Context, string) (string, error) { asked++; return "n", nil }
	if code, _, errs := run("reset", "jane"); code != 1 || asked != 1 || !strings.Contains(errs, "jane was not reset") || msbCalls(bin) != "" {
		t.Fatalf("exit %d, asked %d: %s", code, asked, errs)
	}
	// Past the question the reset begins: here it reads the VMs for the budget, and stops on
	// this fake machine.
	for _, flag := range []string{"--yes", "--check"} {
		os.Remove(filepath.Join(bin, "msb-calls"))
		code, _, errs := run("reset", flag, "jane")
		if code == 0 || asked != 1 || strings.Contains(errs, "was not reset") || !strings.Contains(msbCalls(bin), "msb ls") {
			t.Fatalf("%s: exit %d, asked %d: %s", flag, code, asked, errs)
		}
	}
	if code, _, errs := run("reset", "--force", "jane"); code != 1 || asked != 2 || !strings.Contains(errs, "jane was not reset") {
		t.Fatalf("--force: exit %d, asked %d: %s", code, asked, errs)
	}
}

// create checks the machine first: any problem the doctor finds stops it before sudo or a prompt.
func TestCreateRefusesAMachineThatIsNotReady(t *testing.T) {
	for _, level := range []doctor.Level{doctor.Fail, doctor.Warn} {
		_, bin := home(t)
		machineCheck = func() []doctor.Line {
			return []doctor.Line{{Name: "cpu", Level: doctor.OK, Message: "x86_64"}, {Name: "kvm", Level: level, Message: "/dev/kvm is not usable"}}
		}
		code, out, errs := run("create", "hermes", "--name", "jane")
		if code != 1 || !strings.Contains(out+errs, "/dev/kvm is not usable") || !strings.Contains(errs, "not ready for agents") {
			t.Fatalf("level %d: exit %d: %s%s", level, code, out, errs)
		}
		if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err == nil {
			t.Fatalf("level %d: asked for sudo", level)
		}
	}
}

// doctor exits 1 only on a failure; a note never stops create.
func TestDoctorExitsOnFailuresOnlyAndNotesNeverBlockCreate(t *testing.T) {
	_, bin := home(t)
	for level, want := range map[doctor.Level]int{doctor.Fail: 1, doctor.Warn: 0, doctor.Note: 0, doctor.OK: 0} {
		machineCheck = func() []doctor.Line { return []doctor.Line{{Name: "x", Level: level, Message: "m"}} }
		if code, _, _ := run("doctor"); code != want {
			t.Errorf("level %d: exit %d, want %d", level, code, want)
		}
	}
	machineCheck = func() []doctor.Line {
		return []doctor.Line{{Name: "systemd", Level: doctor.Note, Message: "systemd 255 is older than 259"}}
	}
	run("create", "hermes", "--name", "jane")
	if _, err := os.Stat(filepath.Join(bin, "sudo-calls")); err != nil {
		t.Fatal("a note stopped create before sudo")
	}
}

// Keys kept without a TPM need the user's yes, asked before sudo or any setup: a no, or no
// terminal to ask on, stops create with nothing done. With a TPM, nothing is asked.
func TestCreateAsksBeforeKeepingKeysWithoutATPM(t *testing.T) {
	defer func(saved func(context.Context, string) (string, error)) { readLine = saved }(readLine)
	for name, c := range map[string]struct {
		tier    secret.Tier
		answer  string
		err     error
		asked   bool
		goesOn  bool
		message string
	}{
		"a TPM":               {secret.TPM, "", nil, false, true, "Sealed by this machine's TPM"},
		"host key, declined":  {secret.Host, "n", nil, true, false, "host key only"},
		"host key, no answer": {secret.Host, "", nil, true, false, "host key only"},
		"plain file, no tty":  {secret.File, "", errors.New("private_terminal_required"), true, false, "plain files"},
		"host key, yes":       {secret.Host, "y", nil, true, true, "host key only"},
		"plain file, yes":     {secret.File, "yes", nil, true, true, "plain files"},
	} {
		t.Run(name, func(t *testing.T) {
			h, bin := home(t)
			keyTier = func() secret.Tier { return c.tier }
			asked := false
			readLine = func(_ context.Context, prompt string) (string, error) {
				asked = prompt == "Keep this agent's keys this way? [y/N] "
				return c.answer, c.err
			}
			code, out, errs := run("create", "hermes", "--name", "jane")
			if asked != c.asked || !strings.Contains(out, c.message) {
				t.Fatalf("asked %v: %s%s", asked, out, errs)
			}
			_, sudoErr := os.Stat(filepath.Join(bin, "sudo-calls"))
			if c.goesOn != (sudoErr == nil) {
				t.Fatalf("went on to sudo: %v: %s", sudoErr == nil, errs)
			}
			if !c.goesOn {
				if code != 1 || !strings.Contains(errs, "need your yes") {
					t.Fatalf("exit %d: %s", code, errs)
				}
				if _, err := os.Stat(filepath.Join(h, ".local/state/credentials/jane")); err == nil {
					t.Fatal("a declined create claimed the keys folder")
				}
			}
		})
	}
}

// A resumed creation keeps the tier its keys folder records: it says that one, and asks only
// when it is below the TPM, whatever this machine offers now.
func TestAResumedCreateKeepsItsKeysTier(t *testing.T) {
	defer func(saved func(context.Context, string) (string, error)) { readLine = saved }(readLine)
	for name, c := range map[string]struct {
		recorded, machine secret.Tier
		asked             bool
		message           string
	}{
		"plain files, now a TPM": {secret.File, secret.TPM, true, "plain files"},
		"TPM, now host key only": {secret.TPM, secret.Host, false, "Sealed by this machine's TPM"},
		"no record, now no TPM":  {"", secret.File, false, "Sealed by this machine's TPM"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := home(t)
			keyTier = func() secret.Tier { return c.machine }
			keys := filepath.Join(h, ".local/state/credentials/jane")
			os.MkdirAll(keys, 0o700)
			if c.recorded != "" {
				secret.SetTier(filepath.Dir(keys), "jane", c.recorded)
			}
			asked := false
			readLine = func(context.Context, string) (string, error) { asked = true; return "n", nil }
			_, out, errs := run("create", "hermes", "--name", "jane")
			if asked != c.asked || !strings.Contains(out, c.message) {
				t.Fatalf("asked %v: %s%s", asked, out, errs)
			}
		})
	}
}

// troupe knows no type: any well formed name is a kit to look for in the registry.
func TestAnyKitNameIsAType(t *testing.T) {
	for _, name := range []string{"hermes", "coder", "bouncer", "a", "my-new-type", "x2"} {
		if !kitType(name) {
			t.Errorf("%s refused", name)
		}
	}
	for _, name := range []string{"", "-x", "x-", "2x", "a_b", "a.b", "a/b", strings.Repeat("a", 64)} {
		if kitType(name) {
			t.Errorf("%q accepted", name)
		}
	}
}

// A registry answers alike for a kit it does not hold and one a login may not read, so a
// mistyped type looks refused: with a login Docker holds and the registry accepts, create stops
// there and never asks for a token that would replace it.
func TestARefusedReadNeverReplacesAWorkingLogin(t *testing.T) {
	_, bin := home(t)
	docker := published.Docker{Log: io.Discard}
	fake := func(login string) {
		os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"docker $*\" >> \""+bin+"/calls\"\n"+
			"[ \"$1\" = login ] && "+login+"\nexit 1\n"), 0o755)
	}
	fake("exit 0")
	err := keepLogin(context.Background(), docker, "ghcr.io", "ghcr.io/example/nosuchtype")
	if err == nil || !strings.Contains(err.Error(), "no ghcr.io/example/nosuchtype kit, or this machine's Docker login cannot read it") {
		t.Fatalf("%v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(bin, "calls"))
	if string(calls) != "docker login ghcr.io\n" {
		t.Fatalf("calls %q: the check gives Docker no user and no token", calls)
	}
	// No login the registry accepts: nothing to keep, so create goes on to ask for a token.
	fake("exit 1")
	if err := keepLogin(context.Background(), docker, "ghcr.io", "ghcr.io/example/hermes"); err != nil {
		t.Fatal(err)
	}
}
