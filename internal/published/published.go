// Package published turns a published agent kit into what troupe needs on the host: it resolves
// a kit's latest version to that version's own tag, keeps the kit's label and its
// /usr/share/troupe/ files in troupe's data folder, and writes a new agent's folder on that kit.
//
// The kit is the publisher's, read through the operator's Docker: its files are read from a tar
// stream with a size cap, as plain files and folders only.
package published

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/starknet-innovation/troupe/internal/registry"
)

// Image is one published kit version, pinned.
type Image struct {
	Reference string // REGISTRY/TYPE:VERSION
	Type      string // the repository's last component
	Version   string // the image's org.opencontainers.image.version label
	Hermes    string // the image's org.host.hermes.version label: the Hermes version
}

// ErrAccess means the registry refused this machine's Docker login (or there is none).
var ErrAccess = errors.New("registry_access_refused")

// ErrMissing means the registry said it holds no such kit, or no such version of one. It says so
// only to a login that may read there: to anyone else a missing kit looks refused (ErrAccess).
var ErrMissing = errors.New("kit_not_found")

// NoKitError is Resolve's error for a repository the registry says it does not hold.
type NoKitError struct{ Repository string }

func (e NoKitError) Error() string { return "the registry holds no " + e.Repository + " kit" }

// Where a kit keeps what troupe reads, and what it holds.
const (
	troupeFiles = "/usr/share/troupe"
	fileLimit   = 64 << 20 // every file of one kit together
	entryLimit  = 4096
)

var (
	semver    = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	container = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
	// Refusals Docker prints for a missing or refused login.
	refused = regexp.MustCompile(`(?i)unauthorized|denied|authentication required|\b401\b|\b403\b`)
)

// Docker runs the Docker CLI with a deadline, logging the command and its output escaped and
// capped; out, when set, receives stdout instead (unlogged).
type Docker struct {
	Log io.Writer
}

func (d Docker) run(ctx context.Context, timeout time.Duration, out io.Writer, args ...string) (string, error) {
	fmt.Fprintf(d.Log, "$ docker %s\n", strings.Join(args, " "))
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(call, "docker", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, io.MultiWriter(&stderr, d.Log)
	if out != nil {
		cmd.Stdout = out
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	if out == nil {
		d.Log.Write(stdout.Bytes())
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		// Before the refusals: a reference may hold what a refusal looks like (a version 1.403.0).
		if missing(args, stderr.String()) {
			return "", ErrMissing
		}
		if refused.Match(stderr.Bytes()) {
			return "", ErrAccess
		}
		return "", fmt.Errorf("docker %s failed", args[0])
	}
	return strings.TrimSpace(stdout.String()), nil
}

// missing reports whether Docker said the registry does not hold a reference this read named: a
// line ending "REFERENCE: not found", which docker pull and buildx both print (measured on
// ghcr.io, 2026-11-18). Only that exact reference counts: other failures end in "not found" too
// (no image for this platform, a layer the registry lost).
func missing(args []string, stderr string) bool {
	if args[0] != "pull" && args[0] != "buildx" {
		return false
	}
	for _, reference := range args[1:] {
		if !strings.Contains(reference, "/") {
			continue
		}
		for _, line := range strings.Split(stderr, "\n") {
			if strings.HasSuffix(strings.TrimSpace(line), reference+": not found") {
				return true
			}
		}
	}
	return false
}

// Resolve pulls repository:latest (REGISTRY/TYPE), reads the kit and Hermes versions its
// labels name, and pins that version's own tag, which never moves: it pulls REGISTRY/TYPE:VERSION.
func (d Docker) Resolve(ctx context.Context, repository string) (Image, error) {
	latest := repository + ":latest"
	if _, err := d.run(ctx, 60*time.Minute, nil, "pull", "--quiet", latest); errors.Is(err, ErrMissing) {
		return Image{}, NoKitError{Repository: repository}
	} else if err != nil {
		return Image{}, err
	}
	out, err := d.run(ctx, time.Minute, nil, "image", "inspect", latest, "--format",
		`{{index .Config.Labels "org.opencontainers.image.version"}} {{index .Config.Labels "org.host.hermes.version"}}`)
	if err != nil {
		return Image{}, err
	}
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return Image{}, fmt.Errorf("%s: unreadable image labels", latest)
	}
	img := Image{Type: path.Base(repository), Version: fields[0], Hermes: fields[1]}
	switch {
	case !semver.MatchString(img.Version):
		return Image{}, fmt.Errorf("%s: no MAJOR.MINOR.PATCH version label", latest)
	case !semver.MatchString(img.Hermes):
		return Image{}, fmt.Errorf("%s: no Hermes version label", latest)
	}
	img.Reference = repository + ":" + img.Version
	if _, err := d.run(ctx, 60*time.Minute, nil, "pull", "--quiet", img.Reference); errors.Is(err, ErrMissing) {
		return Image{}, fmt.Errorf("%s names version %s, which the registry does not hold", latest, img.Version)
	} else if err != nil {
		return Image{}, err
	}
	return img, nil
}

// LoggedIn reports whether this machine's Docker holds a login the registry host accepts: Docker
// authenticates with what it has stored and, given no terminal, never asks for one. The login
// is left as it is.
func (d Docker) LoggedIn(ctx context.Context, host string) bool {
	_, err := d.run(ctx, time.Minute, nil, "login", host)
	return err == nil
}

// Public reports whether anyone can read the kit at reference, without a login: Docker reads its
// manifest with an empty configuration, so no stored credential is used.
func (d Docker) Public(ctx context.Context, reference string) bool {
	empty, err := os.MkdirTemp("", "troupe-docker-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(empty)
	call, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(call, "docker", "manifest", "inspect", reference)
	// DOCKER_AUTH_CONFIG carries credentials whatever the configuration folder holds.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "DOCKER_CONFIG=") && !strings.HasPrefix(v, "DOCKER_AUTH_CONFIG=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "DOCKER_CONFIG="+empty)
	fmt.Fprintf(d.Log, "$ DOCKER_CONFIG=(empty) docker manifest inspect %s\n", reference)
	cmd.Stderr = d.Log
	return cmd.Run() == nil
}

// Extract keeps what troupe reads of the pinned kit in data/kits/TYPE-VERSION once: its label as
// services.json, defaults.json and settings.json, its /usr/share/troupe/ files beside them (the
// templates, the tools, the Slack app manifest), its seeds under files/home/.hermes, and
// troupe's own record (kit.json). A folder already there is reused.
func (d Docker) Extract(ctx context.Context, data string, img Image) (string, error) {
	folder := registry.KitFolder(data, img.Reference)
	if folder == "" {
		return "", fmt.Errorf("%s is not a pinned reference", img.Reference)
	}
	if kept, err := registry.ReadPublished(folder); err == nil {
		if kept.Reference != img.Reference {
			return "", fmt.Errorf("%s holds %s, not %s", folder, kept.Reference, img.Reference)
		}
		if kept.Format != Format {
			return "", decodeForError(img.Reference, ErrOldFormat)
		}
		return folder, nil
	}
	if err := os.MkdirAll(filepath.Dir(folder), 0o700); err != nil {
		return "", err
	}
	// The label first: a kit this troupe cannot read stops before its files are copied out.
	kit, err := d.Label(ctx, img.Reference)
	if err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(folder), ".extract-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	id, err := d.run(ctx, 10*time.Minute, nil, "create", img.Reference)
	if err != nil {
		return "", err
	}
	if !container.MatchString(id) {
		return "", errors.New("docker create gave no container ID")
	}
	defer d.run(context.Background(), time.Minute, nil, "rm", id)
	reader, writer := io.Pipe()
	copied := make(chan error, 1)
	go func() {
		_, err := d.run(ctx, 10*time.Minute, writer, "cp", id+":"+troupeFiles, "-")
		writer.CloseWithError(err)
		copied <- err
	}()
	unpackErr := unpack(reader, staging)
	reader.CloseWithError(errors.New("stopped"))
	if err := <-copied; err != nil && unpackErr == nil {
		return "", err
	}
	if unpackErr != nil {
		return "", unpackErr
	}
	// A copy of the kit's seeds, which troupe checks the new VM against.
	need := "files/home/.hermes/config.yaml"
	if info, err := os.Lstat(filepath.Join(staging, filepath.FromSlash(need))); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s: the kit has no %s", img.Reference, need)
	}
	if err := kit.write(staging); err != nil {
		return "", err
	}
	record, err := json.MarshalIndent(registry.Published{Reference: img.Reference, Type: img.Type,
		Version: img.Version, Hermes: img.Hermes, Format: kit.Format}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(staging, registry.PublishedFile), append(record, '\n'), 0o644); err != nil {
		return "", err
	}
	if err := os.Chmod(staging, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(staging, folder); err != nil {
		return "", err
	}
	return folder, nil
}

// unpack writes the tar stream of /usr/share/troupe (docker cp names its entries troupe/...)
// into dir: plain files and folders only, no path outside it, the seeds/ folder as
// files/home/.hermes, never a file the label owns, and at most fileLimit bytes in all.
func unpack(stream io.Reader, dir string) error {
	archive := tar.NewReader(stream)
	total, entries := int64(0), 0
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the kit's files: %w", err)
		}
		if entries++; entries > entryLimit {
			return errors.New("the kit's files: too many entries")
		}
		name := path.Clean(header.Name)
		top, rest, _ := strings.Cut(name, "/")
		if top != path.Base(troupeFiles) || strings.HasPrefix(name, "/") || strings.Contains("/"+name+"/", "/../") {
			return fmt.Errorf("the kit's files: unexpected entry %q", header.Name)
		}
		if rest == "" || labelFiles[rest] {
			continue
		}
		if first, after, _ := strings.Cut(rest, "/"); first == "seeds" {
			rest = path.Join("files/home/.hermes", after)
		}
		target := filepath.Join(dir, filepath.FromSlash(rest))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if total += header.Size; total > fileLimit {
				return errors.New("the kit's files are larger than 64 MiB")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(file, io.LimitReader(archive, header.Size))
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("the kit's files: %q is not a plain file or folder", header.Name)
		}
	}
}

// Defaults are a kit's default sizes, and the profile troupe chat opens when that is not
// Hermes's default one (defaults.json).
type Defaults struct {
	CPUs      int `json:"cpus"`
	MemoryGiB int `json:"memory_gib"`
	RootGiB   int `json:"root_gib"`
	DockerGiB int `json:"docker_gib"`
	// ChatProfile is a Hermes profile of the kit's; "": the default one.
	ChatProfile string `json:"chat_profile,omitempty"`
}

// profileName is the form Hermes gives a profile's name.
var profileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ReadDefaults reads a kit folder's defaults.json.
func ReadDefaults(folder string) (Defaults, error) {
	var d Defaults
	data, err := os.ReadFile(filepath.Join(folder, "defaults.json"))
	if err != nil {
		return d, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&d); err != nil || d.check() != nil {
		return Defaults{}, fmt.Errorf("%s: malformed defaults", filepath.Join(folder, "defaults.json"))
	}
	return d, nil
}

// The largest sizes troupe takes, from a kit or a flag: past any machine, and small enough that
// no sum of them overflows.
const (
	MaxCPUs      = 1024
	MaxMemoryGiB = 1 << 16
	MaxDiskGiB   = 1 << 20
)

func (d Defaults) check() error {
	if d.CPUs < 1 || d.MemoryGiB < 1 || d.RootGiB < 1 || d.DockerGiB < 0 ||
		d.CPUs > MaxCPUs || d.MemoryGiB > MaxMemoryGiB || d.RootGiB > MaxDiskGiB || d.DockerGiB > MaxDiskGiB ||
		d.ChatProfile != "" && !profileName.MatchString(d.ChatProfile) {
		return errors.New("malformed defaults")
	}
	return nil
}

// Setting is one value a kit asks for at create, never a key: the answer goes into the agent's
// .env as ENV=value. Every setting is optional; a non-empty answer must match Pattern whole.
type Setting struct {
	Env     string `json:"env"`
	Prompt  string `json:"prompt"`
	Help    string `json:"help,omitempty"` // printed before the prompt: what the value is and how to change it later
	Pattern string `json:"pattern"`
}

// SettingLimit is the most settings one kit may declare.
const SettingLimit = 64

var settingEnv = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)

// ReadSettings reads and checks a kit folder's settings.json, in the order create asks; a kit
// without one has none. Slack's settings are troupe's own, never a kit's.
func ReadSettings(folder string) ([]Setting, error) {
	path := filepath.Join(folder, "settings.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var declared struct {
		Settings []Setting `json:"settings"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&declared); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := checkSettings(declared.Settings); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return declared.Settings, nil
}

func checkSettings(settings []Setting) error {
	if len(settings) > SettingLimit {
		return fmt.Errorf("more than %d settings", SettingLimit)
	}
	seen := map[string]bool{}
	for _, s := range settings {
		_, compileErr := regexp.Compile(s.Pattern)
		if !settingEnv.MatchString(s.Env) || strings.HasPrefix(s.Env, "SLACK_") || seen[s.Env] ||
			strings.TrimSpace(s.Prompt) == "" || len(s.Prompt) > 200 || len([]rune(s.Help)) > 500 ||
			strings.IndexFunc(s.Prompt+s.Help, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 ||
			s.Pattern == "" || compileErr != nil {
			return fmt.Errorf("setting %q is malformed", s.Env)
		}
		seen[s.Env] = true
	}
	return nil
}

// Agent is what a new agent's folder holds.
type Agent struct {
	Name        string // the ID: the VM's name, the folders', the keys'
	DisplayName string // the name people read, as given
	Image       Image
	Sizes       Defaults
	Soul        []byte // the agent's SOUL.md; empty leaves Hermes's own default
	Created     time.Time
	// Env is the agent's .env (its settings, never a key); empty writes a comment only.
	Env []byte
	// SlackEnv is the agent's own Slack settings (workspace, boundary channels), kept in its
	// folder and never built into its image; empty means the agent has no Slack.
	SlackEnv []byte
	// Services are the kit's services the agent was given keys for: only these are declared to
	// its VM.
	Services []string
	// Avatar is the agent's profile picture and its extension (png or jpg); empty means none.
	Avatar    []byte
	AvatarExt string
}

// Write creates data/agents/NAME for a new agent and returns it; it refuses a folder already
// there. The folder is written aside and renamed into place, so a failure leaves none.
func Write(data string, a Agent) (string, error) {
	folder := filepath.Join(data, "agents", a.Name)
	if _, err := os.Lstat(folder); err == nil {
		return "", fmt.Errorf("%s already exists", folder)
	}
	if err := os.MkdirAll(filepath.Dir(folder), 0o700); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(folder), "."+a.Name+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	files := map[string]string{
		"files/home/.hermes/.env": "# The agent's settings, written by troupe. Keys are never here: they never enter the VM.\n",
	}
	if len(a.Soul) > 0 {
		files["files/home/.hermes/SOUL.md"] = string(a.Soul)
	}
	if len(a.Env) > 0 {
		files["files/home/.hermes/.env"] = string(a.Env)
	}
	if len(a.SlackEnv) > 0 {
		files["slack.env"] = string(a.SlackEnv)
	}
	if len(a.Avatar) > 0 {
		if a.AvatarExt != "png" && a.AvatarExt != "jpg" {
			return "", fmt.Errorf("an avatar must be png or jpg, not %q", a.AvatarExt)
		}
		files["files/home/.hermes/assets/profile-picture."+a.AvatarExt] = string(a.Avatar)
	}
	for name, text := range files {
		target := filepath.Join(staging, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(target, []byte(text), 0o600); err != nil {
			return "", err
		}
	}
	if err := registry.WriteRecord(staging, registry.Record{Reference: a.Image.Reference, Type: a.Image.Type, Version: a.Image.Version,
		CreatedAt: a.Created.UTC().Format(time.RFC3339), DisplayName: a.DisplayName, Services: a.Services,
		CPUs: a.Sizes.CPUs, MemoryGiB: a.Sizes.MemoryGiB, RootGiB: a.Sizes.RootGiB, DockerGiB: a.Sizes.DockerGiB}); err != nil {
		return "", err
	}
	if err := os.Chmod(staging, 0o700); err != nil {
		return "", err
	}
	if err := os.Rename(staging, folder); err != nil {
		return "", err
	}
	return folder, nil
}

// Login stores a registry token in Docker, through which troupe reads a kit. The token travels
// on stdin only.
func (d Docker) Login(ctx context.Context, host, user string, token []byte) error {
	login, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(login, "docker", "login", host, "--username", user, "--password-stdin")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(token), d.Log, d.Log
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Run(); err != nil {
		return errors.New("docker_login_failed")
	}
	return nil
}

// Change rewrites an agent's record (its sizes, its kit's version, its services) and returns
// how to put the old one back.
func Change(folder string, change func(*registry.Record)) (restore func(), err error) {
	old, err := registry.ReadRecord(folder)
	if err != nil {
		return nil, err
	}
	changed := old
	changed.Services = append([]string{}, old.Services...)
	change(&changed)
	if err := registry.WriteRecord(folder, changed); err != nil {
		return nil, err
	}
	return func() { registry.WriteRecord(folder, old) }, nil
}

// Compare orders two MAJOR.MINOR.PATCH versions: negative when a is older, zero when equal,
// positive when newer.
func Compare(a, b string) (int, error) {
	pa, pb := semver.FindStringSubmatch(a), semver.FindStringSubmatch(b)
	if pa == nil || pb == nil {
		return 0, fmt.Errorf("not MAJOR.MINOR.PATCH versions: %q, %q", a, b)
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x - y, nil
		}
	}
	return 0, nil
}

// Major is a MAJOR.MINOR.PATCH version's MAJOR; "" for anything else.
func Major(version string) string {
	if m := semver.FindStringSubmatch(version); m != nil {
		return m[1]
	}
	return ""
}
