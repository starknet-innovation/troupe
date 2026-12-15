package agent

import (
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/sbx"
	"github.com/starknet-innovation/troupe/internal/secret"
)

func microRecreation(dockerGiB int) *recreation {
	a := &Agent{Name: "ada", Runner: sbx.Runner{Backend: sbx.Microsandbox}}
	return &recreation{Agent: a, o: RecreateOptions{
		Kit: &Kit{Agent: "ada", Reference: "registry.example/kits/coder:1.2.3", CPUs: 8, MemoryGiB: 12, RootGiB: 100, DockerGiB: dockerGiB},
		Secrets: &secret.Store{Agent: "ada", Services: []secret.Service{
			{Name: "provider", Env: "PROVIDER_API_KEY", Hosts: []string{"api.example.com"}},
			{Name: "chat-bot", Placeholder: true, Env: "CHAT_BOT_TOKEN", Hosts: []string{"chat.example.com", "files.example.com"}, Value: "sbx-cs-ada-chat-bot", Carrier: "TROUPE_CHAT_BOT_TOKEN"},
		}}}}
}

func TestMicroCreateArgsDeclareSizePolicyAndSecretsButNoKey(t *testing.T) {
	args := strings.Join(microRecreation(20).microCreateArgs("/t/secrets.yaml"), " ")
	for _, want := range []string{
		"create troupe.local/ada:vm --name ada --pull never --init auto",
		"--cpus 8 --max-cpus 8", "--memory 12G --max-memory 12G", "--root-disk 100G",
		"--mount-owned /var/lib/docker:kind=disk,size=20G",
		"--net-default-egress deny --net-rule allow@dns,allow@public:tcp:443 --tls-bypass *",
		"--secret-conf /t/secrets.yaml",
		"--env HERMES_WRITE_SAFE_ROOT=/home/agent/.hermes:/home/agent/workspace",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("create lacks %q:\n%s", want, args)
		}
	}
	// Secrets are declared in the file only, by variable, placeholder and hosts: a key comes
	// from the call's environment. A native key's placeholder is the one the kits' scripts
	// send; a placeholder service's travels in its own variable and keeps the kit's placeholder.
	conf, err := microRecreation(20).microSecrets()
	want := `PROVIDER_API_KEY:
  value: { "$msb_env": "PROVIDER_API_KEY" }
  placeholder: "proxy-managed"
  allow: ["api.example.com"]
TROUPE_CHAT_BOT_TOKEN:
  value: { "$msb_env": "TROUPE_CHAT_BOT_TOKEN" }
  placeholder: "sbx-cs-ada-chat-bot"
  allow: ["chat.example.com", "files.example.com"]
`
	if err != nil || conf != want || strings.Count(args, "--secret") != 1 {
		t.Errorf("secrets %v:\n%s\n%s", err, conf, args)
	}
	if without := strings.Join(microRecreation(0).microCreateArgs("/t/s"), " "); strings.Contains(without, "--mount-owned") {
		t.Errorf("a kit without a Docker disk got one:\n%s", without)
	}
}

func TestMicroAgentUsesItsOwnUnitAndNoSandboxdProbe(t *testing.T) {
	micro := &Agent{Name: "ada", Runner: sbx.Runner{Backend: sbx.Microsandbox}}
	if micro.Unit() != "hermes-vm@ada.service" {
		t.Errorf("unit %s", micro.Unit())
	}
	if err := micro.probe(t.Context()); err != nil {
		t.Errorf("a microsandbox agent probed sandboxd: %v", err)
	}
	if docker := (&Agent{Name: "ada"}); docker.Unit() != "hermes-gateway@ada.service" {
		t.Errorf("a Docker Sandbox agent's unit changed: %s", docker.Unit())
	}
}

func TestGuestUnitPassesNamesAndNeverValues(t *testing.T) {
	for _, line := range strings.Split(guestUnit, "\n") {
		if strings.HasPrefix(line, "Environment") || strings.HasPrefix(line, "LoadCredential") || strings.HasPrefix(line, "SetCredential") {
			t.Fatalf("the gateway's unit sets a variable itself: %s", line)
		}
	}
	if !strings.Contains(guestUnit, "\nPassEnvironment=%s\n") {
		t.Fatal("the gateway's unit does not take its variables from the VM's environment")
	}
	if !strings.Contains(microDockerfile, "rm -rf /home/agent/.hermes/backups") || !strings.Contains(microDockerfile, "USER agent\n") {
		t.Fatal("the VM image keeps the kit build's backups or ends as root")
	}
}

func TestGitSendsThePlaceholderOnlyToTheGitServicesHosts(t *testing.T) {
	r := microRecreation(20)
	if got := r.microGitConfig(); got != "" {
		t.Fatalf("a kit with no Git service got a credential helper:\n%s", got)
	}
	r.o.Secrets.Services = append(r.o.Secrets.Services,
		secret.Service{Name: "forge", Env: "GH_TOKEN", Hosts: []string{"api.forge.example", "forge.example", "*.forge.example"}})
	want := "[credential \"https://api.forge.example\"]\n\thelper = \"!f() { echo username=x-access-token; echo password=proxy-managed; }; f\"\n" +
		"[credential \"https://forge.example\"]\n\thelper = \"!f() { echo username=x-access-token; echo password=proxy-managed; }; f\"\n"
	if got := r.microGitConfig(); got != want {
		t.Fatalf("git configuration:\n%s", got)
	}
	if !strings.Contains(microDockerfile, "COPY --chmod=644 troupe-vm/gitconfig /etc/troupe/gitconfig") ||
		!strings.Contains(microDockerfile, `path = /etc/troupe/gitconfig\n' >> /etc/gitconfig`) {
		t.Fatal("the image does not include the agent-readable Git configuration")
	}
}
