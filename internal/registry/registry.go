// Package registry reads the agents troupe created and composes their seeds.
//
// An agent is a folder troupe wrote, DATA/agents/NAME: its record (agent.json: the published kit
// it runs, pinned by version, its sizes and the services it has keys for), its own seeds under
// files/home/.hermes (its .env, SOUL and avatar) and its Slack settings. The folder is the only
// record of who an agent is.
//
// troupe keeps the pinned kit's /usr/share/troupe/ files in DATA/kits/TYPE-VERSION, with the
// kit's seeds under files/home/.hermes. The kit's image holds those seeds already; the agent's
// are laid over them, and a path both provide is always a mistake, so composition refuses it.
package registry

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/starknet-innovation/troupe/internal/secret"
)

// seedHome is where a kit and an agent keep the files of the agent's ~/.hermes.
var seedHome = filepath.Join("files", "home", ".hermes")

// Registry reads agents from troupe's data folder.
type Registry struct {
	Data string // troupe's data folder: agents in agents/, their kits' files in kits/
	// Boundary are the Slack channels (public, private) this machine's agents must be unable to
	// reach, from its settings when the command runs; "" for one that is unset.
	Boundary [2]string
}

// pinned is a published kit reference pinned by version: its last path component is the type,
// then the MAJOR.MINOR.PATCH tag.
var pinned = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[a-z0-9]([a-z0-9._-]*[a-z0-9])?)*/([a-z0-9]([a-z0-9._-]*[a-z0-9])?):((0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*))$`)

// PublishedFile is the record troupe writes in a kit's folder; AgentFile, in an agent's.
const (
	PublishedFile = "kit.json"
	AgentFile     = "agent.json"
)

// Published describes a kit troupe has read: the pinned reference, the agent type (the
// repository's last component), the kit version, the Hermes version and the format of the
// kit's label.
type Published struct {
	Reference string `json:"reference"`
	Type      string `json:"type"`
	Version   string `json:"version"`
	Hermes    string `json:"hermes"`
	Format    int    `json:"format"`
}

// KitFolder is where troupe keeps a pinned kit's files.
func KitFolder(data, reference string) string {
	m := pinned.FindStringSubmatch(reference)
	if m == nil {
		return ""
	}
	return filepath.Join(data, "kits", m[5]+"-"+m[7])
}

// ReadPublished reads a kit folder's record; an error means folder is not one.
func ReadPublished(folder string) (Published, error) {
	var p Published
	if err := readStrict(filepath.Join(folder, PublishedFile), &p); err != nil {
		return p, err
	}
	if KitFolder(filepath.Dir(filepath.Dir(folder)), p.Reference) != folder || p.Type == "" {
		return p, fmt.Errorf("%s: does not describe this folder", filepath.Join(folder, PublishedFile))
	}
	return p, nil
}

// Record is an agent's agent.json: what troupe decided at create and changes only itself
// (resize, upgrade, a key added later).
type Record struct {
	Reference   string `json:"reference"` // the kit, pinned: REGISTRY/TYPE:VERSION
	Type        string `json:"type"`
	Version     string `json:"version"`
	CreatedAt   string `json:"created_at"`
	DisplayName string `json:"display_name"`
	CPUs        int    `json:"cpus"`
	MemoryGiB   int    `json:"memory_gib"`
	RootGiB     int    `json:"root_gib"`
	DockerGiB   int    `json:"docker_gib"` // 0: the VM has no Docker disk
	// Services names the kit's services the agent was given keys for: only these are declared
	// to its VM.
	Services []string `json:"services"`
}

// ReadRecord reads an agent folder's record.
func ReadRecord(folder string) (Record, error) {
	var rec Record
	path := filepath.Join(folder, AgentFile)
	if err := readStrict(path, &rec); err != nil {
		return rec, err
	}
	if !pinned.MatchString(rec.Reference) || rec.CPUs < 1 || rec.MemoryGiB < 1 || rec.RootGiB < 1 || rec.DockerGiB < 0 {
		return rec, fmt.Errorf("%s: malformed", path)
	}
	return rec, nil
}

// WriteRecord replaces an agent folder's record: written beside it and renamed into place.
func WriteRecord(folder string, rec Record) error {
	if rec.Services == nil {
		rec.Services = []string{}
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(folder, AgentFile)
	temporary, err := os.CreateTemp(folder, "."+AgentFile+".")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(append(data, '\n')); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

func readStrict(path string, into any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// UnknownAgentError names an agent troupe did not create.
type UnknownAgentError struct {
	Agent, Root string
}

func (e UnknownAgentError) Error() string {
	return fmt.Sprintf("%s is not an agent in %s", e.Agent, e.Root)
}

// Names lists every agent, sorted: the folders one level below DATA/agents whose record names a
// kit troupe has read.
func (r Registry) Names() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(r.Data, "agents"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	found := []string{}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if _, err := r.Record(entry.Name()); err == nil {
			found = append(found, entry.Name())
		}
	}
	sort.Strings(found)
	return found, nil
}

// Folder returns the agent's own folder.
func (r Registry) Folder(agent string) (string, error) {
	if _, err := r.Record(agent); err != nil {
		return "", err
	}
	return filepath.Join(r.Data, "agents", agent), nil
}

// Record returns the agent's record, once its kit's folder is proven to hold that kit.
func (r Registry) Record(agent string) (Record, error) {
	unknown := UnknownAgentError{Agent: agent, Root: filepath.Join(r.Data, "agents")}
	if agent == "" || agent != filepath.Base(agent) || strings.HasPrefix(agent, ".") {
		return Record{}, unknown
	}
	rec, err := ReadRecord(filepath.Join(r.Data, "agents", agent))
	if errors.Is(err, fs.ErrNotExist) {
		return rec, unknown
	}
	if err != nil {
		return rec, err
	}
	// The kit's folder is named TYPE-VERSION; its record says which registry's kit it holds.
	if p, err := ReadPublished(KitFolder(r.Data, rec.Reference)); err != nil || p.Reference != rec.Reference {
		return rec, fmt.Errorf("%s: troupe does not hold its kit %s", agent, rec.Reference)
	}
	return rec, nil
}

// Base returns the folder of the agent's kit.
func (r Registry) Base(agent string) (string, error) {
	rec, err := r.Record(agent)
	if err != nil {
		return "", err
	}
	return KitFolder(r.Data, rec.Reference), nil
}

// Services lists the services the agent has keys for, as its kit declares them, in the kit's
// order. A recorded name the kit does not declare is an error.
func (r Registry) Services(agent string) ([]secret.Service, error) {
	rec, err := r.Record(agent)
	if err != nil {
		return nil, err
	}
	declared, err := secret.KitServices(KitFolder(r.Data, rec.Reference))
	if err != nil {
		return nil, err
	}
	has := map[string]bool{}
	for _, name := range rec.Services {
		has[name] = true
	}
	services := []secret.Service{}
	for _, d := range declared {
		if has[d.Name] {
			services = append(services, d.Service())
			delete(has, d.Name)
		}
	}
	for name := range has {
		return nil, fmt.Errorf("%s: its kit declares no service %q", agent, name)
	}
	return services, nil
}

// Env returns the KEY=VALUE settings of the agent's seed .env (identity and Slack settings, no secrets).
func (r Registry) Env(agent string) (map[string]string, error) {
	folder, err := r.Folder(agent)
	if err != nil {
		return nil, err
	}
	lines, err := readLines(filepath.Join(folder, seedHome, ".env"))
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, line := range lines {
		key, value, found := strings.Cut(line, "=")
		if found && !strings.HasPrefix(strings.TrimLeft(key, " \t"), "#") {
			values[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return values, nil
}

// Seed is one file of an agent's composed home: its path under ~/.hermes and its source.
type Seed struct {
	Path, Source string
}

// Compose lists every seed file of the agent's home, sorted by path: its kit's, then its own,
// refusing a path both provide.
func (r Registry) Compose(agent string) ([]Seed, error) {
	folder, err := r.Folder(agent)
	if err != nil {
		return nil, err
	}
	base, err := r.Base(agent)
	if err != nil {
		return nil, err
	}
	return ComposeKits([]string{base, folder})
}

// ComposeKits lists every seed file these folders provide, the kit's first, as Compose does.
func ComposeKits(kits []string) ([]Seed, error) {
	sources := map[string]string{}
	for _, kit := range kits {
		root := filepath.Join(kit, seedHome)
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		// WalkDir does not enter a linked folder, so start from the real one.
		if real, err := filepath.EvalSymlinks(root); err == nil {
			root = real
		}
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "__pycache__" {
					return filepath.SkipDir
				}
				return nil
			}
			// A link to a folder counts as a folder, as it does for the agent's VM.
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if _, taken := sources[rel]; taken {
				return fmt.Errorf("seed path provided by both the kit and the agent: %s", rel)
			}
			sources[rel] = path
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	seeds := make([]Seed, 0, len(sources))
	for rel, source := range sources {
		seeds = append(seeds, Seed{Path: rel, Source: source})
	}
	sort.Slice(seeds, func(i, j int) bool { return seeds[i].Path < seeds[j].Path })
	return seeds, nil
}

// Materialize writes the agent's composed seed home into dir, keeping each file's mode and time.
func (r Registry) Materialize(agent, dir string) error {
	seeds, err := r.Compose(agent)
	if err != nil {
		return err
	}
	for _, seed := range seeds {
		if err := copyFile(seed.Source, filepath.Join(dir, filepath.FromSlash(seed.Path))); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(source, target string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(target, data, info.Mode().Perm()); err != nil {
		return err
	}
	// WriteFile keeps an existing file's mode; set it explicitly, as a copy would.
	if err := os.Chmod(target, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(target, info.ModTime(), info.ModTime())
}

func readLines(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var lines []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lines = append(lines, strings.TrimSuffix(scanner.Text(), "\r"))
	}
	return lines, scanner.Err()
}
