package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	example = "../../examples/kit"
	kitRef  = "registry.example/kits/coder:1.2.0"
)

// testData is troupe's data folder holding the example kit as troupe keeps one, and two agents
// on it: ada and grace.
func testData(t *testing.T) string {
	t.Helper()
	data := t.TempDir()
	kit := KitFolder(data, kitRef)
	err := filepath.Walk(example, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(example, path)
		// troupe keeps the label's files and the templates at the folder's top.
		rel = strings.TrimPrefix(strings.TrimPrefix(rel, "troupe/"), "templates/")
		text, err := os.ReadFile(path)
		if err == nil {
			write(t, filepath.Join(kit, rel), string(text))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(kit, PublishedFile), `{"reference":"`+kitRef+`","type":"coder","version":"1.2.0","hermes":"0.22.2","format":2}`)
	for _, name := range []string{"ada", "grace"} {
		folder := filepath.Join(data, "agents", name)
		write(t, filepath.Join(folder, seedHome, ".env"), "AGENT_NAME=Ada\n# A comment line is ignored.\nAGENT_ROLE=reviewer\n")
		write(t, filepath.Join(folder, seedHome, "SOUL.md"), "# "+name+"\n")
		if err := WriteRecord(folder, Record{Reference: kitRef, Type: "coder", Version: "1.2.0", CreatedAt: "2026-01-02T03:04:05Z",
			DisplayName: name, CPUs: 4, MemoryGiB: 6, RootGiB: 50, DockerGiB: 10, Services: []string{"slack-bot", "model"}}); err != nil {
			t.Fatal(err)
		}
	}
	return data
}

func TestNamesRecordBaseServicesAndEnv(t *testing.T) {
	data := testData(t)
	r := Registry{Data: data}
	// A folder without a record, a hidden one and a file are not agents.
	write(t, filepath.Join(data, "agents", "notes", "README"), "x")
	write(t, filepath.Join(data, "agents", ".ada-staging", AgentFile), "{}")
	write(t, filepath.Join(data, "agents", "file"), "x")
	names, err := r.Names()
	if err != nil || !reflect.DeepEqual(names, []string{"ada", "grace"}) {
		t.Fatalf("names %v, %v", names, err)
	}
	rec, err := r.Record("ada")
	if err != nil || rec.Reference != kitRef || rec.CPUs != 4 || rec.DockerGiB != 10 {
		t.Fatalf("record %+v, %v", rec, err)
	}
	if base, err := r.Base("ada"); err != nil || base != KitFolder(data, kitRef) {
		t.Fatalf("base %s, %v", base, err)
	}
	// Only the services the agent has keys for, in the kit's order, with the kit's variable and hosts.
	services, err := r.Services("ada")
	if err != nil || len(services) != 2 || services[0].Secret() != "MODEL_API_KEY:passthrough=*@api.example.com" ||
		services[1].Secret() != "SLACK_BOT_TOKEN:passthrough=*@slack.com,files.slack.com" {
		t.Fatalf("services %+v, %v", services, err)
	}
	env, err := r.Env("ada")
	if err != nil || !reflect.DeepEqual(env, map[string]string{"AGENT_NAME": "Ada", "AGENT_ROLE": "reviewer"}) {
		t.Fatalf("env %v, %v", env, err)
	}
	for _, name := range []string{"nobody", "", "../ada", ".ada-staging"} {
		var unknown UnknownAgentError
		if _, err := r.Folder(name); !errors.As(err, &unknown) {
			t.Errorf("%q: err %v", name, err)
		}
	}
}

func TestAnAgentNeedsAReadableRecordAndItsPinnedKitKept(t *testing.T) {
	record := func(data string) string { return filepath.Join(data, "agents/ada", AgentFile) }
	edit := func(old, new string) func(string) {
		return func(data string) {
			text, _ := os.ReadFile(record(data))
			os.WriteFile(record(data), []byte(strings.Replace(string(text), old, new, 1)), 0o600)
		}
	}
	for name, breakIt := range map[string]func(data string){
		"the kit is not kept": func(data string) { os.RemoveAll(KitFolder(data, kitRef)) },
		"the kit's record names another": func(data string) {
			os.WriteFile(filepath.Join(KitFolder(data, kitRef), PublishedFile), []byte(`{"reference":"registry.example/other/coder:1.2.0","type":"coder","version":"1.2.0","hermes":"x","format":2}`), 0o600)
		},
		"the agent follows a tag":      edit(":1.2.0", ":latest"),
		"no sizes":                     edit(`"cpus": 4`, `"cpus": 0`),
		"a field troupe never wrote":   edit(`"cpus"`, `"backend": "x", "cpus"`),
		"a service the kit has not":    edit(`"model"`, `"other"`),
		"an older troupe's folder":     func(data string) { os.Remove(record(data)) },
		"a record that is not JSON":    func(data string) { os.WriteFile(record(data), []byte("x"), 0o600) },
		"a record that is a directory": func(data string) { os.Remove(record(data)); os.Mkdir(record(data), 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			data := testData(t)
			breakIt(data)
			r := Registry{Data: data}
			_, recordErr := r.Record("ada")
			_, servicesErr := r.Services("ada")
			if servicesErr == nil {
				t.Fatalf("read as an agent with its services (record: %v)", recordErr)
			}
			if names, err := r.Names(); err != nil || (recordErr != nil) != !reflect.DeepEqual(names, []string{"ada", "grace"}) {
				t.Fatalf("names %v, %v (record: %v)", names, err, recordErr)
			}
		})
	}
}

func TestComposeLaysTheAgentsSeedsOverTheKitsAndSkipsBytecode(t *testing.T) {
	data := testData(t)
	r := Registry{Data: data}
	write(t, filepath.Join(KitFolder(data, kitRef), seedHome, "scripts", "__pycache__", "x.pyc"), "bytecode")
	// A linked seed folder is read through the link.
	seeds := filepath.Join(data, "agents", "ada", seedHome)
	moved := filepath.Join(t.TempDir(), "seeds")
	if err := os.Rename(seeds, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, seeds); err != nil {
		t.Fatal(err)
	}
	composed, err := r.Compose("ada")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, seed := range composed {
		paths = append(paths, seed.Path)
	}
	if want := []string{".env", "SOUL.md", "config.yaml", "skills/house-rules/SKILL.md"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths %v, want %v", paths, want)
	}
	write(t, filepath.Join(data, "agents", "grace", seedHome, "config.yaml"), "agent override\n")
	if _, err := r.Compose("grace"); err == nil || err.Error() != "seed path provided by both the kit and the agent: config.yaml" {
		t.Fatalf("err %v", err)
	}
}

func TestMaterializeKeepsBytesModeAndTime(t *testing.T) {
	data := testData(t)
	source := filepath.Join(data, "agents", "ada", seedHome, "SOUL.md")
	stamp := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chmod(source, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(source, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := (Registry{Data: data}).Materialize("ada", out); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(out, "SOUL.md"))
	if err != nil || info.Mode().Perm() != 0o600 || !info.ModTime().Equal(stamp) {
		t.Fatalf("%v: %v", info, err)
	}
	got, _ := os.ReadFile(filepath.Join(out, "skills", "house-rules", "SKILL.md"))
	want, _ := os.ReadFile(filepath.Join(example, seedHome, "skills", "house-rules", "SKILL.md"))
	if len(want) == 0 || string(got) != string(want) {
		t.Fatal("materialized bytes differ")
	}
}

func TestSlackManifestRefusesANamedBaseManifest(t *testing.T) {
	data := testData(t)
	path := filepath.Join(KitFolder(data, kitRef), "slack-app-manifest.json")
	text, _ := os.ReadFile(path)
	write(t, path, strings.Replace(string(text), `"name": "AGENT"`, `"name": "Someone"`, 1))
	if _, err := (Registry{Data: data}).SlackManifest("ada"); err == nil {
		t.Fatal("a manifest that already names the app was accepted")
	}
}

func TestSlackManifestNamesTheAppAndKeepsOrder(t *testing.T) {
	manifest, err := (Registry{Data: testData(t)}).SlackManifest("grace")
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Display  struct{ Name string } `json:"display_information"`
		Features struct {
			Bot struct {
				DisplayName string `json:"display_name"`
			} `json:"bot_user"`
		} `json:"features"`
	}
	if err := json.Unmarshal(manifest, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Display.Name != "Grace" || decoded.Features.Bot.DisplayName != "Grace" {
		t.Fatalf("names %+v", decoded)
	}
	text := string(manifest)
	if strings.Index(text, "display_information") > strings.Index(text, "oauth_config") {
		t.Fatal("key order not kept")
	}
	if !strings.Contains(text, "\n  \"display_information\": {\n    \"name\": \"Grace\",") {
		t.Fatalf("not indented like the source:\n%s", text)
	}
}

func TestEncodeStringMatchesPythonJSON(t *testing.T) {
	cases := map[string]string{
		"plain":         `"plain"`,
		"quote\"back\\": `"quote\"back\\"`,
		"tab\tnl\n":     `"tab\tnl\n"`,
		"\x01":          `"\u0001"`,
		"café <&>":      `"café <&>"`,
	}
	for in, want := range cases {
		var out bytes.Buffer
		encodeString(&out, in)
		if out.String() != want {
			t.Errorf("encodeString(%q) = %s, want %s", in, out.String(), want)
		}
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}
