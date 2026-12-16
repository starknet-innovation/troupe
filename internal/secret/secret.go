// Package secret keeps each agent's API keys on the host, as strongly as the machine allows
// (see Tier), and hands them to the one program that uses them: msb, which takes them from the
// environment of the call that starts the agent's VM and swaps them into requests to the hosts
// each key is for. A key is never shown, printed or logged, and never enters the VM: the agent
// only ever sees a placeholder.
package secret

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/starknet-innovation/troupe/internal/sudo"
)

// Service is one key an agent uses: msb reads it from the host variable Env when the VM starts,
// sets Env in the VM to a placeholder, and swaps the key in on requests to Hosts only.
type Service struct {
	Name  string   `json:"name"`
	Env   string   `json:"env"`
	Hosts []string `json:"hosts"`
}

// Secret is the service as msb's --secret takes it: VARIABLE:passthrough=*@HOST,HOST. The key goes
// to those hosts only. passthrough lets the placeholder, which is no secret, go to any other host
// as it is: without it msb refuses the whole request, so an agent that had read a placeholder
// (its environment, its own configuration) could not reach its model again in that conversation.
func (s Service) Secret() string {
	return s.Env + ":passthrough=*@" + strings.Join(s.Hosts, ",")
}

// ServicesFile is the file of a kit's source that declares its services.
const ServicesFile = "services.json"

// KitService is one service a kit declares: how create asks for its key, the variable the
// gateway reads it from and the hosts the key may go to.
type KitService struct {
	Name     string   `json:"name"`
	Prompt   string   `json:"prompt"`
	Help     string   `json:"help,omitempty"` // printed before the prompt: what the key is and where to get it
	Required bool     `json:"required,omitempty"`
	Slack    bool     `json:"slack,omitempty"`
	Env      string   `json:"env"`
	Hosts    []string `json:"hosts"`
}

// Service is the kit's service as an agent that has its key holds it.
func (k KitService) Service() Service { return Service{Name: k.Name, Env: k.Env, Hosts: k.Hosts} }

// domainName is a host name a key may go to.
var domainName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// ServiceLimit is the most services one kit may declare.
const ServiceLimit = 64

// KitServices reads and checks the services.json of a kit's source, in the order create asks.
func KitServices(base string) ([]KitService, error) {
	path := filepath.Join(base, ServicesFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var declared struct {
		Services []KitService `json:"services"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&declared); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := CheckKitServices(declared.Services); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return declared.Services, nil
}

// CheckKitServices checks the services a kit declares, wherever they were read from: at least
// one, each well formed, no name and no variable twice.
func CheckKitServices(services []KitService) error {
	if len(services) == 0 {
		return errors.New("no services")
	}
	if len(services) > ServiceLimit {
		return fmt.Errorf("more than %d services", ServiceLimit)
	}
	seen := map[string]bool{}
	for _, s := range services {
		bad := !serviceName.MatchString(s.Name) || seen[s.Name] || strings.TrimSpace(s.Prompt) == "" || len(s.Prompt) > 200 ||
			utf8.RuneCountInString(s.Help) > 500 || strings.IndexFunc(s.Prompt+s.Help, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0
		if reservedEnv.MatchString(s.Env) {
			return fmt.Errorf("service %q uses %s, a variable microsandbox or the system reads", s.Name, s.Env)
		}
		bad = bad || !envName.MatchString(s.Env) || seen["$"+s.Env] || len(s.Hosts) == 0
		for _, h := range s.Hosts {
			bad = bad || !domainName.MatchString(h)
		}
		if bad {
			return fmt.Errorf("service %q is malformed", s.Name)
		}
		seen[s.Name], seen["$"+s.Env] = true, true
	}
	return nil
}

// A service name becomes a file name and a credential name; an env name, an environment
// variable.
var (
	serviceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	envName     = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	// reservedEnv are the variables no key may take: the calls that carry the keys run msb with
	// them in their environment, where these say what msb runs, trusts and writes, and where.
	reservedEnv = regexp.MustCompile(`^(TMPDIR|PATH|HOME|USER|LOGNAME|SHELL|TERM|LANG|REQUESTS_CA_BUNDLE|CURL_CA_BUNDLE|NODE_EXTRA_CA_CERTS|(LC|LD|MSB|XDG|TROUPE|HERMES|SSL)_.*)$`)
)

// Tier is how an agent's keys are kept on this host, strongest first. create picks the
// strongest the machine offers and asks before anything weaker than TPM.
type Tier string

const (
	TPM  Tier = "tpm"  // systemd-creds, sealed by the TPM and the host key
	Host Tier = "host" // systemd-creds, the host key only: a copy of the disk can read them
	File Tier = "file" // a plain file only the host user can read
)

// Describe is what an agent's keys get at this tier, for a line people read.
func (t Tier) Describe() string {
	switch t {
	case TPM:
		return "keys are sealed by this machine's TPM"
	case Host:
		return "no usable TPM: keys are encrypted with the host key only, so anyone with a copy of this disk can read them"
	}
	return "no systemd-creds from systemd 256 or newer: keys are plain files only your user can read, so anyone with a copy of this disk can read them"
}

// Upgrade is what this machine needs for TPM sealing, from this tier.
func (t Tier) Upgrade() string {
	if t == File {
		return "systemd 256 or newer with systemd-creds, and a TPM 2.0"
	}
	return "a TPM 2.0: enable it in the firmware, or on EC2 use an AMI registered with NitroTPM"
}

var firstNumber = regexp.MustCompile(`[0-9]+`)

// Detect is the strongest tier this machine offers. run is a program's standard output.
func Detect(run func(name string, args ...string) (string, error)) Tier {
	out, err := run("systemctl", "--version")
	version, _ := strconv.Atoi(firstNumber.FindString(out))
	// The VM's unit runs as the host user, so it decrypts with systemd-creds --user, from systemd 256.
	if err != nil || version < 256 {
		return File
	}
	if _, err := run("systemd-creds", "--version"); err != nil {
		return File
	}
	// has-tpm2 moved from systemd-creds to systemd-analyze in 257; 0 means full support
	// (firmware, driver, system, subsystem, libraries).
	for _, tool := range []string{"systemd-analyze", "systemd-creds"} {
		if _, err := run(tool, "has-tpm2", "--quiet"); err == nil {
			return TPM
		}
	}
	return Host
}

// DetectHere is Detect on this machine, each program with a deadline.
func DetectHere() Tier {
	return Detect(func(name string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, name, args...).Output()
		return string(out), err
	})
}

// tierFile records an agent's tier in its keys folder. Agents created before tiers have none:
// theirs is TPM.
const tierFile = "tier"

// SetTier records the tier create chose, in the agent's keys folder (which create made).
func SetTier(root, agent string, t Tier) error {
	return os.WriteFile(filepath.Join(root, agent, tierFile), []byte(string(t)+"\n"), 0o600)
}

// Store is an agent's keys on this host.
type Store struct {
	Agent    string
	Services []Service
	// Root holds one folder per agent: ~/.local/state/credentials.
	Root string
	// ReadSecret reads the secret from the operator; tests replace it.
	ReadSecret func(prompt string) ([]byte, error)
}

// DefaultRoot is where secrets live.
func DefaultRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "credentials")
}

func (s *Store) service(name string) (Service, error) {
	var names []string
	for _, svc := range s.Services {
		if svc.Name == name {
			return svc, nil
		}
		names = append(names, svc.Name)
	}
	sort.Strings(names)
	return Service{}, fmt.Errorf("%s has no service %q; its services: %s", s.Agent, name, strings.Join(names, ", "))
}

// Tier is the agent's tier, as its creation recorded it.
func (s *Store) Tier() (Tier, error) {
	path := filepath.Join(s.Root, s.Agent, tierFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return TPM, nil
	}
	if err != nil || !info.Mode().IsRegular() || owner(info) != os.Getuid() || info.Size() > 16 {
		return "", Failure{"unknown_key_tier"}
	}
	data, _ := os.ReadFile(path)
	switch t := Tier(strings.TrimSpace(string(data))); t {
	case TPM, Host, File:
		return t, nil
	}
	return "", Failure{"unknown_key_tier"}
}

// tier is the agent's tier where a failure has already been reported (Set and Check read it
// first): TPM when unreadable.
func (s *Store) tier() Tier {
	if t, err := s.Tier(); err == nil {
		return t
	}
	return TPM
}

// File is where a service's key lives; Name is its systemd credential name.
func (s *Store) File(svc Service) string {
	if s.tier() == File {
		return filepath.Join(s.Root, s.Agent, svc.Name+".key")
	}
	return filepath.Join(s.Root, s.Agent, svc.Name+".cred")
}
func (s *Store) Name(svc Service) string { return s.Agent + "-" + svc.Name }

// header starts every ciphertext systemd 259 writes for host+tpm2 user-scoped credentials
// (AES-256-GCM, HOST_AND_TPM2_HMAC_SCOPED, no signed PCR policy); hostHeader, for host-only
// user-scoped ones (HOST_SCOPED), both from systemd's creds-util.h. Each tier accepts only its
// own, so a weaker ciphertext never stands in for a TPM-sealed one.
var (
	header, _     = hex.DecodeString("ef4ac13679a9480ea7db68897f9f165d")
	hostHeader, _ = hex.DecodeString("55b9ed1d38594d43a8319d2ebb332ac6")
)

// checkFile accepts only a private regular file in private folders, holding the tier's format:
// a ciphertext with its header, or for File any non-empty content, read only by its owner. It
// reads a ciphertext's format; a plain key it only opens, never reading the secret.
func checkFile(path string, tier Tier) error {
	uid := os.Getuid()
	for _, dir := range []string{filepath.Dir(filepath.Dir(path)), filepath.Dir(path)} {
		info, err := os.Lstat(dir)
		if err != nil {
			return errors.New("missing")
		}
		if !info.IsDir() || owner(info) != uid || info.Mode().Perm() != 0o700 {
			return errors.New("unsafe_folder")
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("missing")
	}
	mode := os.FileMode(0o600)
	if tier == File {
		mode = 0o400
	}
	if !info.Mode().IsRegular() || owner(info) != uid || info.Mode().Perm() != mode || info.Size() == 0 || info.Size() >= 16384 {
		return errors.New("unsafe_file")
	}
	if tier == File {
		file, err := os.Open(path)
		if err != nil {
			return errors.New("unreadable")
		}
		file.Close()
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return errors.New("unreadable")
	}
	want := header
	if tier == Host {
		want = hostHeader
	}
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(data)), ""))
	if err != nil || len(raw) <= 100 || !bytes.Equal(raw[:16], want) {
		return errors.New("wrong_format")
	}
	return nil
}

func owner(info os.FileInfo) int {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}

// decrypts proves the key reads back as the VM's start will read it, discarding the plaintext: a
// ciphertext opens with this machine's keys; a plain file was already read by checkFile.
func (s *Store) decrypts(svc Service, path string) bool {
	if s.tier() == File {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemd-creds", "--user", "--no-ask-password", "--name="+s.Name(svc), "decrypt", path, "-")
	return cmd.Run() == nil // stdout is discarded: the secret never reaches a buffer here
}

// Environ reads every service's key as "VARIABLE=key", for the environment of an msb call that
// starts the agent's VM or declares a secret: msb takes each secret's value from there and
// keeps it in the VM's process on the host. The caller passes it on and keeps no copy.
func (s *Store) Environ(ctx context.Context) ([]string, error) {
	var env []string
	for _, svc := range s.Services {
		if !envName.MatchString(svc.Env) {
			return nil, Failure{svc.Name + "_has_no_variable"}
		}
		path := s.File(svc)
		var key []byte
		var err error
		if s.tier() == File {
			key, err = os.ReadFile(path)
		} else {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			key, err = exec.CommandContext(ctx, "systemd-creds", "--user", "--no-ask-password", "--name="+s.Name(svc), "decrypt", path, "-").Output()
			cancel()
		}
		value := strings.TrimRight(string(key), "\r\n")
		clear(key)
		if err != nil || value == "" || strings.ContainsAny(value, "\x00\r\n") {
			return nil, Failure{svc.Name + "_does_not_decrypt"}
		}
		env = append(env, svc.Env+"="+value)
	}
	return env, nil
}

// Failure is a refusal with a short class; it never carries a secret.
type Failure struct{ Class string }

func (f Failure) Error() string { return f.Class }

// Set asks for a secret, stores it at the agent's tier and replaces the stored one only once
// the new file is proven. The VM reads it at its next start.
func (s *Store) Set(ctx context.Context, name string) error {
	svc, err := s.service(name)
	if err != nil {
		return Failure{err.Error()}
	}
	if os.Geteuid() == 0 {
		return Failure{"run as your own user, not root"}
	}
	tier, err := s.Tier()
	if err != nil {
		return err
	}
	// Encryption reads the root-only host key; a plain file needs no sudo.
	if tier != File {
		if err := sudo.Ask(ctx, os.Stdin); err != nil {
			return Failure{"sudo_required"}
		}
	}
	// Refuse redirected folders rather than following them.
	for _, dir := range []string{s.Root, filepath.Join(s.Root, s.Agent)} {
		if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return Failure{"folder_is_symlink"}
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if info, err := os.Lstat(dir); err != nil || owner(info) != os.Getuid() || info.Mode().Perm() != 0o700 {
			return Failure{"unsafe_folder"}
		}
	}
	path := s.File(svc)
	temporary, err := os.CreateTemp(filepath.Dir(path), ".enroll.")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	account, err := user.Current()
	if err != nil {
		temporary.Close()
		return err
	}
	value, err := s.ReadSecret(fmt.Sprintf("Enter %s's %s secret (hidden): ", s.Agent, svc.Name))
	if err != nil || ctx.Err() != nil {
		clear(value)
		temporary.Close()
		if errors.Is(err, ErrInterrupted) || ctx.Err() != nil {
			return ErrInterrupted
		}
		return Failure{err.Error()}
	}
	if len(bytes.TrimSpace(value)) == 0 {
		temporary.Close()
		return Failure{"empty_input"}
	}
	var encryptErr error
	switch tier {
	case File:
		_, encryptErr = temporary.Write(value)
		if encryptErr == nil {
			encryptErr = temporary.Chmod(0o400)
		}
	default:
		key := []string{"--with-key=host+tpm2", "--tpm2-pcrs=", "--tpm2-public-key-pcrs="}
		if tier == Host {
			key = []string{"--with-key=host"}
		}
		args := append(append([]string{"-n", "systemd-creds", "--uid=" + account.Username}, key...),
			"--no-ask-password", "--name="+s.Name(svc), "encrypt", "-", "-")
		encrypt := exec.CommandContext(ctx, "sudo", args...)
		encrypt.Stdin, encrypt.Stdout = bytes.NewReader(value), temporary
		encryptErr = encrypt.Run()
	}
	clear(value)
	syncErr := temporary.Sync()
	temporary.Close()
	if encryptErr != nil || syncErr != nil || checkFile(temporary.Name(), tier) != nil || !s.decrypts(svc, temporary.Name()) {
		return Failure{"encryption_or_verification_failed; the stored secret is unchanged"}
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		dir.Sync()
		dir.Close()
	}
	return nil
}

// Result is one service's check on the host.
type Result struct {
	Service string
	Problem string // empty when the key is stored, private and reads back
}

// Check verifies every service's key on the host: a private key file in the agent's tier's
// format that reads back. It never reads a secret's value.
func (s *Store) Check() []Result {
	tier, tierErr := s.Tier()
	var results []Result
	for _, svc := range s.Services {
		r := Result{Service: svc.Name}
		path := s.File(svc)
		switch {
		case tierErr != nil:
			r.Problem = tierErr.Error()
		case checkFile(path, tier) != nil:
			r.Problem = checkFile(path, tier).Error()
		case !s.decrypts(svc, path):
			r.Problem = "does_not_decrypt"
		}
		results = append(results, r)
	}
	return results
}

// Sources is Check as one error naming the first service that fails.
func (s *Store) Sources() error {
	for _, r := range s.Check() {
		if r.Problem != "" {
			return Failure{r.Service + "_" + r.Problem}
		}
	}
	return nil
}
