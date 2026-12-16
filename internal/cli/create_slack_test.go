package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/starknet-innovation/troupe/internal/config"
	"github.com/starknet-innovation/troupe/internal/progress"
	"github.com/starknet-innovation/troupe/internal/published"
)

var (
	png  = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 64)...)
	jpeg = append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte{2}, 64)...)
)

// avatarServer serves paths as given, and trusts its own certificate for the test.
func avatarServer(t *testing.T, routes map[string][]byte) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-http":
			// A plain http server that does serve a PNG: only the redirect rule can refuse it.
			plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(png) }))
			t.Cleanup(plain.Close)
			http.Redirect(w, r, plain.URL+"/a.png", http.StatusFound)
		case "/to-https":
			http.Redirect(w, r, "/a.png", http.StatusFound)
		default:
			body, ok := routes[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Write(body)
		}
	}))
	t.Cleanup(server.Close)
	original := avatarClient
	client := server.Client()
	client.Timeout, client.CheckRedirect = 5*time.Second, original.CheckRedirect
	avatarClient = client
	t.Cleanup(func() { avatarClient = original })
	return server
}

func TestAnAvatarIsAPNGOrJPEGFromAFileOrHTTPS(t *testing.T) {
	server := avatarServer(t, map[string][]byte{"/a.png": png, "/a.jpg": jpeg})
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "me.png"), png, 0o644)
	for from, want := range map[string]string{
		filepath.Join(dir, "me.png"): "png",
		server.URL + "/a.png":        "png",
		server.URL + "/a.jpg":        "jpg",
		server.URL + "/to-https":     "png",
	} {
		data, ext, err := readAvatar(context.Background(), from)
		if err != nil || ext != want || len(data) == 0 {
			t.Errorf("%s: %s %v", from, ext, err)
		}
	}
}

func TestAnAvatarThatIsNotAnImageOrTooLargeOrUnsafeIsRefused(t *testing.T) {
	big := append(append([]byte{}, png...), bytes.Repeat([]byte{0}, avatarLimit)...)
	server := avatarServer(t, map[string][]byte{"/text": []byte("<html>hello</html>"), "/big.png": big})
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hello"), 0o644)
	for name, from := range map[string]string{
		"a text file":          filepath.Join(dir, "notes.txt"),
		"a missing file":       filepath.Join(dir, "absent.png"),
		"a web page":           server.URL + "/text",
		"a picture over 5 MiB": server.URL + "/big.png",
		"plain http":           strings.Replace(server.URL, "https://", "http://", 1) + "/a.png",
		"a redirect to http":   server.URL + "/to-http",
		"a missing page":       server.URL + "/absent.png",
	} {
		if _, _, err := readAvatar(context.Background(), from); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// kitWithSlack is a published coder-like kit's folder: its Slack manifest and its env template.
func kitWithSlack(t *testing.T) string {
	t.Helper()
	kit := t.TempDir()
	os.WriteFile(filepath.Join(kit, "slack-app-manifest.json"), []byte(`{"display_information":{"name":"AGENT"},"features":{"bot_user":{"display_name":"AGENT"}},"oauth_config":{"scopes":{"bot":["chat:write"]}}}`), 0o644)
	os.WriteFile(filepath.Join(kit, "env"), []byte("# kit settings\nVITE_CONFIG_NATIVE_IGNORE_WARNING=true\nSLACK_ALLOW_BOTS=none"), 0o644)
	return kit
}

// Creating the app leaves nothing in the operator's folder: the link carries the whole manifest,
// alone on its line and plain, so copying the line copies a working address on any terminal.
func TestTheSlackAppIsALinkAloneOnItsLineAndWritesNothing(t *testing.T) {
	kit := kitWithSlack(t)
	dir := t.TempDir()
	t.Chdir(dir)
	var out bytes.Buffer
	printer := &progress.Printer{Agent: "Mr. Doyle", Out: &out, Err: &out, Now: time.Now}
	if err := slackApp(printer, kit, "Mr. Doyle"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left %v in the operator's folder", entries)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 || lines[0] != "Mr. Doyle Slack: Open this link to create the Slack app. Pick the workspace, review and click Create:" {
		t.Fatalf("lines %q", lines)
	}
	if !strings.HasPrefix(lines[1], "https://api.slack.com/apps?new_app=1&manifest_json=") || strings.ContainsAny(lines[1], " \x1b") {
		t.Fatalf("link line %q", lines[1])
	}
	link, err := url.Parse(lines[1])
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(link.Query().Get("manifest_json")), &decoded); err != nil {
		t.Fatalf("the link's manifest: %v", err)
	}
	if info, _ := decoded["display_information"].(map[string]any); info["name"] != "Mr. Doyle" {
		t.Fatalf("the link's manifest names %v", decoded["display_information"])
	}
}

// Each Slack token's help comes right before its own prompt, after the link; the icon step, only
// for an agent with a picture, waits until both tokens are in.
func TestEachSlackTokenIsAskedRightAfterItsHelp(t *testing.T) {
	defer func(saved func(context.Context, string) (string, error)) { readLine = saved }(readLine)
	defer func(saved func(context.Context) func(string) ([]byte, error)) { readSecret = saved }(readSecret)
	kit := kitWithSlack(t)
	home(t)
	os.WriteFile(filepath.Join(kit, "services.json"), []byte(`{"services":[
 {"name":"other","prompt":"Other","help":"Other help","env":"OTHER_API_KEY","hosts":["api.example.com"]},
 {"name":"slack-app","prompt":"App","help":"App help","slack":true,"env":"SLACK_APP_TOKEN","hosts":["slack.com"]},
 {"name":"slack-bot","prompt":"Bot","help":"Bot help","slack":true,"env":"SLACK_BOT_TOKEN","hosts":["slack.com"]}]}`), 0o644)
	for _, avatar := range []bool{false, true} {
		var out bytes.Buffer
		readSecret = func(context.Context) func(string) ([]byte, error) {
			return func(prompt string) ([]byte, error) { out.WriteString(prompt + "\n"); return nil, nil }
		}
		readLine = func(context.Context, string) (string, error) { out.WriteString("manager\n"); return "U0MANAGER1", nil }
		printer := &progress.Printer{Agent: "Jane", Out: &out, Err: &out, Now: time.Now}
		if _, err := askKeys(env{ctx: context.Background(), out: &out, err: &out}, printer, kit, "jane", "Jane", avatar); err != nil {
			t.Fatal(err)
		}
		want := []string{"Jane keys: Other help.", "Other (hidden, Enter to skip): ", "Jane Slack: Open this link", "https://api.slack.com/",
			"Jane Slack: App help.", "App (hidden, Enter to skip): ", "Jane Slack: Bot help.", "Bot (hidden, Enter to skip): "}
		if avatar {
			want = append(want, "Jane Slack: Optionally, open Settings > Basic Information > Display Information > App icon")
		}
		want = append(want, "manager")
		got := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		if len(got) != len(want) {
			t.Fatalf("avatar %v: %q", avatar, got)
		}
		for i := range want {
			if !strings.HasPrefix(got[i], want[i]) {
				t.Fatalf("avatar %v, line %d: %q, want %q", avatar, i, got[i], want[i])
			}
		}
	}
}

func TestAnAgentsSettingsComeFromTheKitTemplateAndItsSlackAnswers(t *testing.T) {
	kit := kitWithSlack(t)
	k := keys{slackManager: "U0ONE1234"}
	env, slackEnv, err := agentSettings(kit, k, config.Machine{BoundaryPublic: "C0PUB12345"})
	if err != nil {
		t.Fatal(err)
	}
	if string(env) != "# kit settings\nVITE_CONFIG_NATIVE_IGNORE_WARNING=true\nSLACK_ALLOW_BOTS=none\nSLACK_MANAGER=U0ONE1234\nSLACK_ALLOWED_USERS=U0ONE1234\nSLACK_HOME_CHANNEL=U0ONE1234\n" {
		t.Fatalf("env %q", env)
	}
	if string(slackEnv) != "SLACK_WORKSPACE=\n" {
		t.Fatalf("slack.env %q", slackEnv)
	}
	// The kit's settings come last, as answered.
	k.settings = []string{"TEAM_NAME=blue", "REGION="}
	env, _, err = agentSettings(kit, k, config.Machine{})
	if err != nil || !strings.HasSuffix(string(env), "SLACK_HOME_CHANNEL=U0ONE1234\nTEAM_NAME=blue\nREGION=\n") {
		t.Fatalf("env %q %v", env, err)
	}
	// A kit without Slack or a template: no Slack settings, the comment-only .env.
	env, slackEnv, err = agentSettings(t.TempDir(), keys{}, config.Machine{})
	if err != nil || len(env) != 0 || len(slackEnv) != 0 {
		t.Fatalf("%q %q %v", env, slackEnv, err)
	}
}

// A setting may not set a line the kit's template already sets, or a service's variable.
func TestAKitSettingCannotShadowTheKitsOwnLines(t *testing.T) {
	kit := kitWithSlack(t)
	write := func(env string) {
		os.WriteFile(filepath.Join(kit, "settings.json"), []byte(`{"settings":[{"env":"`+env+`","prompt":"P","pattern":"x"}]}`), 0o644)
	}
	write("TEAM_NAME")
	if settings, err := kitSettings(kit); err != nil || len(settings) != 1 {
		t.Fatalf("%v %v", settings, err)
	}
	write("VITE_CONFIG_NATIVE_IGNORE_WARNING")
	if _, err := kitSettings(kit); err == nil {
		t.Fatal("a template line accepted")
	}
	os.WriteFile(filepath.Join(kit, "services.json"), []byte(`{"services":[
 {"name":"search","prompt":"Search","env":"SEARCH_API_KEY","hosts":["search.example.com"]}]}`), 0o644)
	write("SEARCH_API_KEY")
	if _, err := kitSettings(kit); err == nil {
		t.Fatal("a service's variable accepted")
	}
	if settings, err := kitSettings(t.TempDir()); err != nil || settings != nil {
		t.Fatalf("a kit without settings: %v %v", settings, err)
	}
}

// Each setting is asked in order; Enter leaves it empty, a wrong answer is asked again, and a
// third wrong one stops.
func TestKitSettingsAreAskedAndMatchTheirPattern(t *testing.T) {
	defer func(saved func(context.Context, string) (string, error)) { readLine = saved }(readLine)
	var out bytes.Buffer
	printer := &progress.Printer{Agent: "Jane", Out: &out, Err: &out, Now: time.Now}
	e := env{ctx: context.Background(), out: &out, err: &out}
	settings := []published.Setting{
		{Env: "TEAM_NAME", Prompt: "Team name", Help: "Change it later in chat.", Pattern: "[a-z]+(,[a-z]+)*"},
		{Env: "REGION", Prompt: "Region", Pattern: "eu|us"},
	}
	var prompts []string
	answers := []string{"Blue Team", "blue,red", ""}
	readLine = func(_ context.Context, prompt string) (string, error) {
		prompts = append(prompts, prompt)
		a := answers[0]
		answers = answers[1:]
		return a, nil
	}
	lines, err := askSettings(e, printer, settings)
	if err != nil || strings.Join(lines, "\n") != "TEAM_NAME=blue,red\nREGION=" {
		t.Fatalf("%q %v", lines, err)
	}
	if prompts[0] != "Team name (Enter to skip): " || !strings.Contains(out.String(), "Change it later in chat.") ||
		!strings.Contains(out.String(), "try again") {
		t.Fatalf("%q\n%s", prompts, out.String())
	}
	// The pattern matches the whole answer, never a part of it.
	readLine = func(context.Context, string) (string, error) { return "eu-west", nil }
	if _, err := askSettings(e, printer, settings[1:]); err == nil {
		t.Fatal("three wrong answers accepted")
	}
	// Even a pattern that admits anything never lets a dotenv comment, quote or expansion through.
	for _, answer := range []string{"a #b", `"a"`, "'a'", "$HOME", `a\b`, "`a`", "a\x1bb"} {
		readLine = func(context.Context, string) (string, error) { return answer, nil }
		if _, err := askSettings(e, printer, []published.Setting{{Env: "ANY", Prompt: "Any", Pattern: ".*"}}); err == nil {
			t.Fatalf("%q accepted", answer)
		}
	}
}

// The manager is asked as a member ID; a wrong answer says where to find one, and a third stops.
func TestTheManagerIsAMemberID(t *testing.T) {
	defer func(saved func(context.Context, string) (string, error)) { readLine = saved }(readLine)
	var out bytes.Buffer
	printer := &progress.Printer{Agent: "Jane", Out: &out, Err: &out, Now: time.Now}
	e := env{ctx: context.Background(), out: &out, err: &out}
	answers := []string{"@jane", "C0123456789", "W0123456789"}
	readLine = func(context.Context, string) (string, error) { a := answers[0]; answers = answers[1:]; return a, nil }
	if manager, err := askSlackManager(e, printer); err != nil || manager != "W0123456789" {
		t.Fatalf("%q %v", manager, err)
	}
	if !strings.Contains(out.String(), "Copy member ID") {
		t.Fatalf("no hint:\n%s", out.String())
	}
	readLine = func(context.Context, string) (string, error) { return "Jane", nil }
	if _, err := askSlackManager(e, printer); err == nil {
		t.Fatal("three wrong answers accepted")
	}
}

// The manager is asked right after the last Slack key, even when that key is optional and
// skipped; skipped keys are never stored.
func TestTheManagerIsAskedAfterASkippedSlackKey(t *testing.T) {
	defer func(saved func(context.Context, string) (string, error)) { readLine = saved }(readLine)
	defer func(saved func(context.Context) func(string) ([]byte, error)) { readSecret = saved }(readSecret)
	kit := kitWithSlack(t)
	h, _ := home(t)
	os.WriteFile(filepath.Join(kit, "services.json"), []byte(`{"services":[
 {"name":"slack-bot","prompt":"Bot","required":false,"slack":true,"env":"SLACK_BOT_TOKEN","hosts":["slack.com"]},
 {"name":"other","prompt":"Other","required":false,"env":"OTHER_API_KEY","hosts":["api.example.com"]}]}`), 0o644)
	var prompts []string
	readSecret = func(context.Context) func(string) ([]byte, error) {
		return func(prompt string) ([]byte, error) { prompts = append(prompts, prompt); return nil, nil }
	}
	readLine = func(_ context.Context, prompt string) (string, error) {
		prompts = append(prompts, prompt)
		return "U0MANAGER1", nil
	}
	var out bytes.Buffer
	printer := &progress.Printer{Agent: "Jane", Out: &out, Err: &out, Now: time.Now}
	t.Chdir(t.TempDir())
	k, err := askKeys(env{ctx: context.Background(), out: &out, err: &out}, printer, kit, "jane", "Jane", false)
	if err != nil || k.slackManager != "U0MANAGER1" || len(k.services) != 0 {
		t.Fatalf("%+v %v", k, err)
	}
	if _, err := os.Stat(filepath.Join(h, ".local/state/credentials/jane")); err == nil {
		t.Fatal("a skipped key was stored")
	}
	if len(prompts) != 3 || !strings.HasPrefix(prompts[1], "Manager's Slack member ID") {
		t.Fatalf("prompts %q", prompts)
	}
}
