package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/starknet-innovation/troupe/internal/guest"
	"github.com/starknet-innovation/troupe/internal/registry"
)

// Kit is everything troupe reads from an agent's folder and its kit's, read and checked once.
type Kit struct {
	Agent        string
	Base, Folder string
	// Reference is the kit, pinned (REGISTRY/TYPE:VERSION); Hermes, the Hermes version its
	// image's label names. The sizes are the agent's own (its record).
	Reference    string
	Hermes       string
	CPUs         int
	MemoryGiB    int
	RootGiB      int
	DockerGiB    int
	Seeds        []guest.File
	Manifest     []byte // {"sha256": {path: hash}} of every composed seed
	ConfigSHA    string
	Declarations string // one hash of the records the VM is created from
	Slack        *SlackKit
	SeedCheck    *guest.File // the kit's tools/seed-check.py, sent as kit/seed-check.py
	Setup        *guest.File // the kit's tools/setup.py
	Moved        *guest.File // the kit's tools/moved.py
}

// SlackKit is the agent's Slack workspace (its slack.env) and this machine's boundary channels. The agent's
// manager, allowlist and home are in its .env, live state the manager changes by telling it.
type SlackKit struct {
	Team, Public, Private string
	Scopes                []string
	// File is the agent's slack.env, where its workspace is recorded at its first Slack setup.
	File string
}

// seedLimit bounds what one recreate sends into the VM.
const seedLimit = 64 << 20

var (
	slackID   = regexp.MustCompile(`\b[TUWCD]0[A-Z0-9]{8,}\b`)
	teamID    = regexp.MustCompile(`^T[A-Z0-9]{1,31}$`)
	channelID = regexp.MustCompile(`^C[A-Z0-9]+$`)
	memberID  = regexp.MustCompile(`^[UW][A-Z0-9]+$`)
	envLine   = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*=`)
	semver    = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

// ReadKit composes the agent's seeds and runs the generic checks every kit must pass: no path
// from both the kit and the agent, a well-formed .env and, for Slack kits, well-formed Slack IDs, a manager on the
// allowlist, the home not a boundary channel and no Slack ID in SOUL.md or the skills (Slack IDs live in
// config only; the model never needs one). Kit-specific rules run in a VM (tools/seed-check.py).
func ReadKit(reg registry.Registry, agent string) (*Kit, error) {
	rec, err := reg.Record(agent)
	if err != nil {
		return nil, err
	}
	k := &Kit{Agent: agent, Base: registry.KitFolder(reg.Data, rec.Reference), Folder: filepath.Join(reg.Data, "agents", agent),
		Reference: rec.Reference, CPUs: rec.CPUs, MemoryGiB: rec.MemoryGiB, RootGiB: rec.RootGiB, DockerGiB: rec.DockerGiB}
	published, err := registry.ReadPublished(k.Base)
	if err != nil {
		return nil, err
	}
	if !semver.MatchString(published.Hermes) {
		return nil, fmt.Errorf("%s: no Hermes version", filepath.Join(k.Base, registry.PublishedFile))
	}
	k.Hermes = published.Hermes
	seeds, err := reg.Compose(agent)
	if err != nil {
		return nil, err
	}
	hashes := map[string]string{}
	total := 0
	for _, seed := range seeds {
		data, err := os.ReadFile(seed.Source)
		if err != nil {
			return nil, err
		}
		if total += len(data); total > seedLimit {
			return nil, errors.New("the composed seeds are larger than 64 MiB")
		}
		sum := sha256.Sum256(data)
		hashes[seed.Path] = hex.EncodeToString(sum[:])
		k.Seeds = append(k.Seeds, guest.File{Name: "seeds/" + seed.Path, Data: data})
	}
	k.ConfigSHA = hashes["config.yaml"]
	if k.Manifest, err = json.Marshal(map[string]any{"sha256": hashes}); err != nil {
		return nil, err
	}
	if err := k.checkSeeds(reg); err != nil {
		return nil, err
	}
	for name, slot := range map[string]**guest.File{"seed-check.py": &k.SeedCheck, "setup.py": &k.Setup, "moved.py": &k.Moved} {
		data, err := os.ReadFile(filepath.Join(k.Base, "tools", name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		*slot = &guest.File{Name: "kit/" + name, Data: data}
	}
	k.Declarations, err = k.declarations()
	return k, err
}

// envFile reads KEY=VALUE lines, skipping blanks and comments; a malformed line or a repeated
// key is an error.
func envFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !envLine.MatchString(line) {
			return nil, fmt.Errorf("%s: malformed line", path)
		}
		key, value, _ := strings.Cut(line, "=")
		if _, seen := values[key]; seen {
			return nil, fmt.Errorf("%s: %s is set twice", path, key)
		}
		values[key] = value
	}
	return values, nil
}

func (k *Kit) seed(path string) []byte {
	for _, f := range k.Seeds {
		if f.Name == "seeds/"+path {
			return f.Data
		}
	}
	return nil
}

func (k *Kit) checkSeeds(reg registry.Registry) error {
	envPath := filepath.Join(k.Folder, "files", "home", ".hermes", ".env")
	env, err := envFile(envPath)
	if err != nil {
		return fmt.Errorf("the agent's .env: %w", err)
	}
	// The agent's workspace is its own, empty until its first Slack setup; its boundary channels
	// are this machine's settings as they are now, so one set after the agent was created still
	// applies to it.
	file := filepath.Join(k.Folder, "slack.env")
	workspace, err := envFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	s := &SlackKit{Team: workspace["SLACK_WORKSPACE"], Public: reg.Boundary[0], Private: reg.Boundary[1], File: file}
	manager, home := env["SLACK_MANAGER"], env["SLACK_HOME_CHANNEL"]
	optional := func(value string, valid *regexp.Regexp) bool {
		return value == "" || valid.MatchString(value)
	}
	switch {
	case !optional(s.Team, teamID):
		return errors.New("slack.env: SLACK_WORKSPACE must be a workspace ID (T...)")
	case !optional(s.Public, channelID) || !optional(s.Private, channelID):
		return errors.New("slack.env: the boundary channels must be channel IDs (C...)")
	case !memberID.MatchString(manager):
		return errors.New("the agent's .env: SLACK_MANAGER must be a member ID (U... or W...)")
	case home != manager && !channelID.MatchString(home):
		// The manager's member ID is their DM with the agent.
		return errors.New("the agent's .env: SLACK_HOME_CHANNEL must be a channel ID (C...) or the manager's member ID")
	case home == s.Public || home == s.Private:
		return errors.New("the agent's .env: the home channel cannot be a boundary channel")
	}
	allowed := strings.Split(env["SLACK_ALLOWED_USERS"], ",")
	for _, member := range allowed {
		if !memberID.MatchString(member) {
			return errors.New("the agent's .env: SLACK_ALLOWED_USERS must list member IDs (U... or W...)")
		}
	}
	if !slices.Contains(allowed, manager) {
		return errors.New("the agent's .env: SLACK_ALLOWED_USERS must include the manager")
	}
	for _, f := range k.Seeds {
		path := strings.TrimPrefix(f.Name, "seeds/")
		if (path == "SOUL.md" || strings.HasPrefix(path, "skills/")) && slackID.Match(f.Data) {
			return fmt.Errorf("a Slack ID in %s: Slack IDs belong in the .env and config only", path)
		}
	}
	data, err := os.ReadFile(filepath.Join(k.Base, "slack-app-manifest.json"))
	if err != nil {
		return err
	}
	var manifest struct {
		OAuth struct {
			Scopes struct {
				Bot []string `json:"bot"`
			} `json:"scopes"`
		} `json:"oauth_config"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil || len(manifest.OAuth.Scopes.Bot) == 0 {
		return errors.New("slack-app-manifest.json: no bot scopes")
	}
	s.Scopes = append([]string(nil), manifest.OAuth.Scopes.Bot...)
	sort.Strings(s.Scopes)
	k.Slack = s
	return nil
}

// declarations hashes the records the VM itself is created from (the agent's, with its kit's
// pinned reference and its sizes, and troupe's record of that kit), so a resumed recreate can
// refuse when they changed.
func (k *Kit) declarations() (string, error) {
	sum := sha256.New()
	for _, path := range []string{filepath.Join(k.Folder, registry.AgentFile), filepath.Join(k.Base, registry.PublishedFile)} {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(sum, "%s %d\n", filepath.Base(path), len(data))
		sum.Write(data)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// ManifestSHA is the seed manifest's hash, recorded at preflight.
func (k *Kit) ManifestSHA() string {
	sum := sha256.Sum256(k.Manifest)
	return hex.EncodeToString(sum[:])
}

// slackRequest is the Slack guest job's request. The job reads the tokens from the VM's
// environment, where each holds its placeholder; none is in the request.
func (k *Kit) slackRequest() []byte {
	// Only the boundary channels that are set: an empty one would pass the check vacuously.
	boundary := map[string]string{}
	if k.Slack.Public != "" {
		boundary["public"] = k.Slack.Public
	}
	if k.Slack.Private != "" {
		boundary["private"] = k.Slack.Private
	}
	data, _ := json.Marshal(map[string]any{
		"home":     map[string]string{"scope_id": k.Slack.Team},
		"scopes":   k.Slack.Scopes,
		"boundary": boundary,
	})
	return data
}

// recordWorkspace notes the Slack workspace the agent's first Slack setup found, in its
// own slack.env, so every later setup, probe and continuity check holds the agent to it.
func (k *Kit) recordWorkspace(team string) error {
	if !teamID.MatchString(team) {
		return errors.New("slack_workspace_unreadable")
	}
	data, err := os.ReadFile(k.Slack.File)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	found := false
	for i, line := range lines {
		if strings.HasPrefix(line, "SLACK_WORKSPACE=") {
			lines[i], found = "SLACK_WORKSPACE="+team, true
		}
	}
	if !found {
		lines = append(lines, "SLACK_WORKSPACE="+team)
	}
	temporary, err := os.CreateTemp(filepath.Dir(k.Slack.File), ".slack.env.")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, err = temporary.WriteString(strings.Join(lines, "\n") + "\n")
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), k.Slack.File); err != nil {
		return err
	}
	k.Slack.Team = team
	return nil
}

// kitFiles is what a kit tool call sends: the tool and the composed seeds.
func (k *Kit) kitFiles(tool *guest.File) []guest.File {
	return append([]guest.File{*tool}, k.Seeds...)
}
