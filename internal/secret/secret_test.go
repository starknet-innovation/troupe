package secret

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The secret every test plants; it must never appear in any output, log or argument list.
const planted = "sk-PLANTED-0123456789"

// fakeHost puts fake sudo and systemd-creds on PATH. systemd-creds "encrypts" by writing a
// valid-looking TPM ciphertext and keeping the plaintext in a side file the test reads;
// decrypt succeeds only for files carrying that ciphertext.
type fakeHost struct {
	t    *testing.T
	dir  string
	root string
	out  bytes.Buffer
}

func ciphertext() string { return sealed(header) }

// sealed is a valid-looking ciphertext with the given format header.
func sealed(h []byte) string {
	raw := append(append([]byte{}, h...), bytes.Repeat([]byte{7}, 120)...)
	return base64.StdEncoding.EncodeToString(raw)
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	dir := t.TempDir()
	h := &fakeHost{t: t, dir: dir, root: filepath.Join(dir, "credentials")}
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	write := func(name, text string) { os.WriteFile(filepath.Join(bin, name), []byte(text), 0o755) }
	write("sudo", `#!/bin/sh
d=$(dirname "$0")/..
echo "sudo $*" >> "$d/calls"
[ "$1" = "-v" ] && exit 0
shift
exec "$@"
`)
	write("systemd-creds", `#!/bin/sh
d=$(dirname "$0")/..
echo "systemd-creds $*" >> "$d/calls"
for a in "$@"; do case "$a" in encrypt) mode=encrypt ;; decrypt) mode=decrypt ;; esac; done
if [ "$mode" = encrypt ]; then
  cat > "$d/plaintext"
  [ -f "$d/encrypt-bad" ] && { echo "bm90IGEgY2lwaGVydGV4dA=="; exit 0; }
  case " $* " in *" --with-key=host "*) echo "`+sealed(hostHeader)+`"; exit 0 ;; esac
  echo "`+ciphertext()+`"; exit 0
fi
file=$(for a in "$@"; do case "$a" in /*) echo "$a" ;; esac; done | head -1)
[ -f "$d/decrypt-bad" ] && exit 1
grep -q -e "`+ciphertext()[:20]+`" -e "`+sealed(hostHeader)[:20]+`" "$file" || exit 1
cat "$d/plaintext" 2>/dev/null
exit 0
`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return h
}

func (h *fakeHost) store() *Store {
	return &Store{Agent: "ada", Root: h.root, Services: []Service{
		{Name: "venice", Env: "VENICE_API_KEY", Hosts: []string{"api.venice.ai"}},
		{Name: "slack-bot", Env: "SLACK_BOT_TOKEN", Hosts: []string{"slack.com"}}},
		ReadSecret: func(string) ([]byte, error) { return []byte(planted), nil }}
}

func (h *fakeHost) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(h.dir, name))
	return string(data)
}

// A ciphertext that fails the format or the decryption check never replaces the stored one.
func TestBadCiphertextNeverReplacesTheStoredOne(t *testing.T) {
	for _, flag := range []string{"encrypt-bad", "decrypt-bad"} {
		t.Run(flag, func(t *testing.T) {
			h := newFakeHost(t)
			s := h.store()
			if err := s.Set(context.Background(), "venice"); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(h.root, "ada", "venice.cred")
			before, _ := os.ReadFile(file)
			os.WriteFile(filepath.Join(h.dir, flag), nil, 0o644)
			if err := s.Set(context.Background(), "venice"); err == nil || !strings.Contains(err.Error(), "unchanged") {
				t.Fatalf("err %v", err)
			}
			if after, _ := os.ReadFile(file); !bytes.Equal(before, after) {
				t.Fatal("the stored ciphertext changed")
			}
			if leftovers, _ := filepath.Glob(filepath.Join(h.root, "ada", ".enroll.*")); len(leftovers) != 0 {
				t.Fatalf("temporary files left: %v", leftovers)
			}
		})
	}
}

func TestSymlinkedFolderIsRefused(t *testing.T) {
	h := newFakeHost(t)
	elsewhere := t.TempDir()
	os.Symlink(elsewhere, h.root)
	if err := h.store().Set(context.Background(), "venice"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("err %v", err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatal("wrote through the symlink")
	}
}

func TestEmptyInputIsRefused(t *testing.T) {
	h := newFakeHost(t)
	s := h.store()
	s.ReadSecret = func(string) ([]byte, error) { return []byte("  "), nil }
	if err := s.Set(context.Background(), "venice"); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("err %v", err)
	}
}

func TestInterruptChangesNothing(t *testing.T) {
	h := newFakeHost(t)
	s := h.store()
	s.ReadSecret = func(string) ([]byte, error) { return nil, ErrInterrupted }
	if err := s.Set(context.Background(), "venice"); !errors.Is(err, ErrInterrupted) {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.root, "ada", "venice.cred")); err == nil || strings.Contains(h.read("calls"), "encrypt") {
		t.Fatal("an interrupted set stored something")
	}
}

// tiered is a store whose agent's creation chose tier.
func (h *fakeHost) tiered(tier Tier) *Store {
	h.t.Helper()
	os.MkdirAll(filepath.Join(h.root, "ada"), 0o700)
	if err := SetTier(h.root, "ada", tier); err != nil {
		h.t.Fatal(err)
	}
	return h.store()
}

// An agent with no recorded tier was created before tiers: its keys are TPM sealed.
func TestNoRecordedTierMeansTPM(t *testing.T) {
	h := newFakeHost(t)
	s := h.store()
	if tier, err := s.Tier(); err != nil || tier != TPM {
		t.Fatalf("tier %q err %v", tier, err)
	}
	if err := s.Set(context.Background(), "venice"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.read("calls"), "--with-key=host+tpm2 --tpm2-pcrs= --tpm2-public-key-pcrs=") {
		t.Fatalf("calls:\n%s", h.read("calls"))
	}
}

func TestHostTierEncryptsWithTheHostKeyOnly(t *testing.T) {
	h := newFakeHost(t)
	s := h.tiered(Host)
	if err := s.Set(context.Background(), "venice"); err != nil {
		t.Fatal(err)
	}
	calls := h.read("calls")
	if !strings.Contains(calls, "sudo -n systemd-creds --uid=") || !strings.Contains(calls, " --with-key=host --no-ask-password") || strings.Contains(calls, "tpm2") {
		t.Fatalf("calls:\n%s", calls)
	}
	file := filepath.Join(h.root, "ada", "venice.cred")
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ciphertext %v %v", info, err)
	}
	if results := s.Check(); results[0].Problem != "" {
		t.Fatalf("results %+v", results)
	}
}

// The plain file tier writes the key itself, read only by the host user, without sudo.
func TestFileTierKeepsAPlainFileOnlyItsOwnerCanRead(t *testing.T) {
	h := newFakeHost(t)
	s := h.tiered(File)
	if err := s.Set(context.Background(), "venice"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(h.root, "ada", "venice.key")
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("key file %v %v", info, err)
	}
	if data, _ := os.ReadFile(file); string(data) != planted {
		t.Fatal("the key file does not hold the key")
	}
	calls := h.read("calls")
	if strings.Contains(calls, "sudo") || strings.Contains(calls, "systemd-creds") {
		t.Fatalf("calls:\n%s", calls)
	}
	for _, place := range []string{calls, h.out.String()} {
		if strings.Contains(place, planted) {
			t.Fatal("the secret leaked into an argument list, log or output")
		}
	}
	// A rotation replaces the read only file.
	s.ReadSecret = func(string) ([]byte, error) { return []byte("sk-ROTATED"), nil }
	if err := s.Set(context.Background(), "venice"); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); string(data) != "sk-ROTATED" {
		t.Fatal("the rotation did not replace the key")
	}
	if results := s.Check(); results[0].Problem != "" {
		t.Fatalf("results %+v", results)
	}
	os.Chmod(file, 0o600)
	if results := s.Check(); results[0].Problem != "unsafe_file" {
		t.Fatalf("a writable key file passed: %+v", results[0])
	}
}

// Each tier accepts only its own format: a weaker file never stands in for a stronger one's.
func TestEachTierAcceptsOnlyItsOwnFormat(t *testing.T) {
	for name, c := range map[string]struct {
		tier    Tier
		file    string
		content string
		mode    os.FileMode
	}{
		"host ciphertext for a TPM agent": {TPM, "venice.cred", sealed(hostHeader), 0o600},
		"TPM ciphertext for a host agent": {Host, "venice.cred", ciphertext(), 0o600},
		"plain key for a TPM agent":       {TPM, "venice.cred", planted, 0o600},
		"plain key for a host agent":      {Host, "venice.cred", planted, 0o600},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			s := h.tiered(c.tier)
			os.WriteFile(filepath.Join(h.root, "ada", c.file), []byte(c.content), c.mode)
			if results := s.Check(); results[0].Problem != "wrong_format" {
				t.Fatalf("results %+v", results)
			}
			if err := s.Sources(); err == nil || !strings.Contains(err.Error(), "wrong_format") {
				t.Fatalf("sources: %v", err)
			}
		})
	}
	// A file agent reads only its .key file: a ciphertext beside it is not its key.
	h := newFakeHost(t)
	s := h.tiered(File)
	os.WriteFile(filepath.Join(h.root, "ada", "venice.cred"), []byte(ciphertext()), 0o600)
	if results := s.Check(); results[0].Problem != "missing" {
		t.Fatalf("results %+v", results)
	}
}

func TestAnUnknownTierIsRefused(t *testing.T) {
	h := newFakeHost(t)
	s := h.tiered(Tier("cloud"))
	if err := s.Set(context.Background(), "venice"); err == nil || err.Error() != "unknown_key_tier" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(h.read("calls"), "encrypt") {
		t.Fatal("stored a key under an unknown tier")
	}
	if results := s.Check(); results[0].Problem != "unknown_key_tier" {
		t.Fatalf("results %+v", results)
	}
	if err := s.Sources(); err == nil {
		t.Fatal("sources passed an unknown tier")
	}
	// A marker that is not a small regular file (here, a link to one saying file) is refused too.
	elsewhere := filepath.Join(t.TempDir(), "tier")
	os.WriteFile(elsewhere, []byte("file\n"), 0o600)
	marker := filepath.Join(h.root, "ada", "tier")
	os.Remove(marker)
	os.Symlink(elsewhere, marker)
	if _, err := s.Tier(); err == nil || err.Error() != "unknown_key_tier" {
		t.Fatalf("a linked marker: %v", err)
	}
}

func TestEnvironReadsEachKeyForItsVariableAndRefusesWhatItCannot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ada"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SetTier(root, "ada", File); err != nil {
		t.Fatal(err)
	}
	write := func(name, key string) {
		if err := os.WriteFile(filepath.Join(root, "ada", name+".key"), []byte(key), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	write("provider", "k-one\n")
	write("chat", "k-two")
	store := &Store{Agent: "ada", Root: root, Services: []Service{
		{Name: "provider", Env: "PROVIDER_API_KEY"}, {Name: "chat", Env: "CHAT_TOKEN"}}}
	env, err := store.Environ(context.Background())
	if err != nil || len(env) != 2 || env[0] != "PROVIDER_API_KEY=k-one" || env[1] != "CHAT_TOKEN=k-two" {
		t.Fatalf("%d entries, err %v", len(env), err)
	}
	// A service with no variable, an empty key and a key of two lines are refused by name,
	// never passed on.
	for _, c := range []struct {
		want   string
		change func()
	}{
		{"provider_has_no_variable", func() { store.Services[0].Env = "" }},
		{"chat_does_not_decrypt", func() {
			store.Services[0].Env = "PROVIDER_API_KEY"
			os.Chmod(filepath.Join(root, "ada", "chat.key"), 0o600)
			write("chat", "")
		}},
		{"provider_does_not_decrypt", func() {
			write("chat", "k-two")
			os.Chmod(filepath.Join(root, "ada", "provider.key"), 0o600)
			write("provider", "a\nb\n")
		}},
	} {
		c.change()
		if _, err := store.Environ(context.Background()); err == nil || err.Error() != c.want {
			t.Errorf("want %s, got %v", c.want, err)
		}
	}
}

func TestSetStoresAndNeverShowsTheSecret(t *testing.T) {
	h := newFakeHost(t)
	s := h.store()
	if err := s.Set(context.Background(), "venice"); err != nil {
		t.Fatal(err)
	}
	if h.read("plaintext") != planted {
		t.Fatal("the secret did not reach the encryption")
	}
	file := filepath.Join(h.root, "ada", "venice.cred")
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ciphertext %v %v", info, err)
	}
	for _, dir := range []string{h.root, filepath.Join(h.root, "ada")} {
		if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode %v", dir, info.Mode().Perm())
		}
	}
	if strings.Contains(h.read("calls"), planted) {
		t.Fatal("the secret leaked into an argument list")
	}
	if err := s.Set(context.Background(), "github"); err == nil || !strings.Contains(err.Error(), "slack-bot, venice") {
		t.Fatalf("unknown service: %v", err)
	}
	// venice is fine; slack-bot was never stored; a readable ciphertext is refused.
	if r := s.Check(); r[0].Problem != "" || r[1].Problem != "missing" {
		t.Fatalf("results %+v", r)
	}
	os.Chmod(file, 0o644)
	if r := s.Check(); r[0].Problem != "unsafe_file" || s.Sources() == nil {
		t.Fatalf("a readable ciphertext passed: %+v", r)
	}
}

func TestKitServicesNameTheirVariableAndHosts(t *testing.T) {
	base := t.TempDir()
	good := `{"name":"venice","prompt":"Venice API key","help":"` + strings.Repeat("é", 500) + `","required":true,"env":"VENICE_API_KEY","hosts":["api.venice.ai"]}`
	os.WriteFile(filepath.Join(base, ServicesFile), []byte(`{"services":[`+good+`,
 {"name":"slack-bot","prompt":"Slack bot token","slack":true,"env":"SLACK_BOT_TOKEN","hosts":["slack.com","files.slack.com"]}]}`), 0o644)
	declared, err := KitServices(base)
	if err != nil || len(declared) != 2 || !declared[0].Required || !declared[1].Slack ||
		declared[1].Service().Secret() != "SLACK_BOT_TOKEN:passthrough=*@slack.com,files.slack.com" {
		t.Fatalf("declared %+v, %v", declared, err)
	}
	for name, entry := range map[string]string{
		"the old format":           `{"name":"x","prompt":"p","delivery":"native","domains":["x.com"]}`,
		"no variable":              `{"name":"x","prompt":"p","hosts":["x.com"]}`,
		"a lowercase variable":     `{"name":"x","prompt":"p","env":"x_key","hosts":["x.com"]}`,
		"no hosts":                 `{"name":"x","prompt":"p","env":"X_KEY"}`,
		"a wildcard host":          `{"name":"x","prompt":"p","env":"X_KEY","hosts":["*.x.com"]}`,
		"no prompt":                `{"name":"x","prompt":" ","env":"X_KEY","hosts":["x.com"]}`,
		"a repeated name":          good,
		"a repeated variable":      `{"name":"x","prompt":"p","env":"VENICE_API_KEY","hosts":["x.com"]}`,
		"a name that leaves":       `{"name":"../x","prompt":"p","env":"X_KEY","hosts":["x.com"]}`,
		"help with a control code": `{"name":"x","prompt":"p","help":"see \u001b[31mhere","env":"X_KEY","hosts":["x.com"]}`,
		"help too long":            `{"name":"x","prompt":"p","help":"` + strings.Repeat("h", 501) + `","env":"X_KEY","hosts":["x.com"]}`,
	} {
		os.WriteFile(filepath.Join(base, ServicesFile), []byte(`{"services":[`+good+`,`+entry+`]}`), 0o644)
		if _, err := KitServices(base); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The calls that carry the keys depend on these: a kit's key may never take their place.
	for _, reserved := range []string{"TMPDIR", "PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "LD_PRELOAD", "MSB_HOME", "XDG_RUNTIME_DIR",
		"TROUPE_MSB_HOME", "HERMES_HOME", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"} {
		os.WriteFile(filepath.Join(base, ServicesFile), []byte(`{"services":[`+good+`,{"name":"x","prompt":"p","env":"`+reserved+`","hosts":["x.com"]}]}`), 0o644)
		if _, err := KitServices(base); err == nil || !strings.Contains(err.Error(), "uses "+reserved) {
			t.Errorf("%s: %v", reserved, err)
		}
	}
	// A name that only begins like one is a key's.
	for _, free := range []string{"PATHFINDER_API_KEY", "HOMEPAGE_TOKEN", "LDAP_PASSWORD"} {
		os.WriteFile(filepath.Join(base, ServicesFile), []byte(`{"services":[`+good+`,{"name":"x","prompt":"p","env":"`+free+`","hosts":["x.com"]}]}`), 0o644)
		if _, err := KitServices(base); err != nil {
			t.Errorf("%s: %v", free, err)
		}
	}
}
