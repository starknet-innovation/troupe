package agent

import (
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/secret"
)

func vmRecreation(dockerGiB int) *recreation {
	a := &Agent{Name: "ada"}
	return &recreation{Agent: a, o: RecreateOptions{
		Kit: &Kit{Agent: "ada", Reference: "registry.example.com/kits/coder:1.2.3", CPUs: 8, MemoryGiB: 12, RootGiB: 100, DockerGiB: dockerGiB},
		Secrets: &secret.Store{Agent: "ada", Services: []secret.Service{
			{Name: "provider", Env: "PROVIDER_API_KEY", Hosts: []string{"api.example.com"}},
			{Name: "chat-bot", Env: "CHAT_BOT_TOKEN", Hosts: []string{"chat.example.com", "files.example.com"}},
		}}}}
}

// The creation declares the VM's fixed size, its disks, the network policy and one secret per
// service, by variable and hosts only: a key comes from the call's environment, so nothing of
// it is an argument, and no variable or secret file is passed.
func TestCreateArgsDeclareSizePolicyAndSecretsButNoKey(t *testing.T) {
	list := vmRecreation(20).createArgs()
	args := strings.Join(list, " ")
	want := "create troupe.local/ada:vm --name ada --pull never --init auto" +
		" --cpus 8 --max-cpus 8 --memory 12G --max-memory 12G --root-disk 100G" +
		" --mount-owned /var/lib/docker:kind=disk,size=20G" +
		" --net-default-egress deny --net-rule allow@dns,allow@public:tcp:443 --tls-bypass *" +
		" --secret PROVIDER_API_KEY:passthrough=*@api.example.com --secret CHAT_BOT_TOKEN:passthrough=*@chat.example.com,files.example.com"
	if args != want {
		t.Errorf("create:\n%s\nwant:\n%s", args, want)
	}
	for _, arg := range list {
		if arg == "--env" || arg == "--secret-conf" || strings.HasPrefix(arg, "--env=") || strings.HasPrefix(arg, "--secret-conf=") {
			t.Errorf("create passes %s:\n%s", arg, args)
		}
	}
	if without := strings.Join(vmRecreation(0).createArgs(), " "); strings.Contains(without, "--mount-owned") || strings.Contains(without, "docker") {
		t.Errorf("a kit without a Docker disk got one:\n%s", without)
	}
}

func TestAnAgentsUnitAndImageCarryItsName(t *testing.T) {
	a := &Agent{Name: "ada"}
	if a.Unit() != "hermes-vm@ada.service" || image("ada") != "troupe.local/ada:vm" {
		t.Errorf("unit %s image %s", a.Unit(), image("ada"))
	}
}

// The evidence of the gateway is its service in the VM: active with a main process. A VM that
// is not running has no gateway and is never booted to ask.
func TestGatewayEvidenceIsItsServiceInTheVM(t *testing.T) {
	h := newHost(t)
	g, err := h.agent.gateway(t.Context())
	if err != nil || !g.Active || g.PID != "4242" || g.signature() != "4242 4242" || h.agent.gatewayStopped(t.Context()) {
		t.Fatalf("running: %+v %v", g, err)
	}
	for name, c := range map[string]struct {
		unit            string
		active, stopped bool
	}{
		"stopped":                 {"ActiveState=inactive\nMainPID=0\n", false, true},
		"failed":                  {"ActiveState=failed\nMainPID=0\n", false, true},
		"active without process":  {"ActiveState=active\nMainPID=0\n", false, true},
		"stopping, still running": {"ActiveState=deactivating\nMainPID=4242\n", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.write("gw", c.unit)
			g, err := h.agent.gateway(t.Context())
			if err != nil || g.Active != c.active || h.agent.gatewayStopped(t.Context()) != c.stopped {
				t.Fatalf("%+v %v", g, err)
			}
		})
	}
	// An answer that does not describe the service proves nothing either way.
	for name, unit := range map[string]string{"empty": "", "no process line": "ActiveState=inactive\n"} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.write("gw", unit)
			if _, err := h.agent.gateway(t.Context()); err == nil || h.agent.gatewayStopped(t.Context()) {
				t.Fatalf("err %v", err)
			}
		})
	}
	h = newHost(t)
	h.write("fail-show", "")
	if _, err := h.agent.gateway(t.Context()); err == nil || h.agent.gatewayStopped(t.Context()) {
		t.Fatalf("an unanswered question read as an answer: %v", err)
	}
	h = newHost(t)
	h.stopped()
	h.write("gw", "ActiveState=active\nMainPID=4242\n") // never read: the VM is not running
	if g, err := h.agent.gateway(t.Context()); err != nil || g.Active || !h.agent.gatewayStopped(t.Context()) || h.calls() != "" {
		t.Fatalf("stopped VM: %+v %v\n%s", g, err, h.calls())
	}
}

// Stopping the gateway leaves the VM up: its service is stopped through the VM's systemd, the
// drain is cleared, and the service is proven to have no process.
func TestGatewayStopLeavesTheVMUp(t *testing.T) {
	h := newHost(t)
	if err := h.agent.gatewayStop(t.Context()); err != nil {
		t.Fatalf("%v\n%s", err, h.calls())
	}
	h.order("guest systemctl stop hermes-gateway.service", "job stop-gateway")
	if strings.Contains(h.calls(), "msb stop") || strings.Contains(h.calls(), "systemctl stop hermes-vm@") || !strings.Contains(h.read("vms"), "ada old Running") {
		t.Fatalf("the VM was stopped:\n%s", h.calls())
	}
	for name, plant := range map[string]string{"systemd refuses": "fail-gateway-stop", "the job fails": "fail-stop-gateway", "a process is left": "gateway-survives"} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.write(plant, "")
			if err := h.agent.gatewayStop(t.Context()); err == nil {
				t.Fatal("passed")
			}
		})
	}
}

// adopt hands a VM running outside its unit to the unit, starts a stopped one through the unit,
// and changes nothing when the unit already runs the VM.
func TestAdoptMakesTheUnitTheVMsOwner(t *testing.T) {
	h := newHost(t)
	if err := h.agent.adopt(t.Context(), "creation"); err != nil || h.calls() != "" {
		t.Fatalf("owned already: %v\n%s", err, h.calls())
	}
	h = newHost(t)
	h.write("unit-hermes-vm@ada.service", "inactive\n")
	h.write("unit-stop-leaves-vm", "") // the unit does not run this VM, so its stop does not reach it
	if err := h.agent.adopt(t.Context(), "creation"); err != nil {
		t.Fatalf("%v\n%s", err, h.calls())
	}
	h.order("systemctl stop hermes-vm@ada.service", "msb stop --timeout 100 ada", "systemctl start hermes-vm@ada.service")
	h = newHost(t)
	h.stopped()
	if err := h.agent.adopt(t.Context(), "backup"); err != nil || strings.Contains(h.calls(), "msb stop") || strings.Contains(h.calls(), "BOOTED") {
		t.Fatalf("stopped: %v\n%s", err, h.calls())
	}
	h.order("systemctl stop hermes-vm@ada.service", "systemctl start hermes-vm@ada.service")
	h = newHost(t)
	h.stopped()
	h.write("fail-unit-start", "")
	if err := h.agent.adopt(t.Context(), "backup"); failureClass(err) != "vm_unit_start_failed" {
		t.Fatalf("err %v", err)
	}
}

func TestSecretProblems(t *testing.T) {
	model := secret.Service{Name: "model", Env: "MODEL_API_KEY", Hosts: []string{"api.example.com"}}
	slack := secret.Service{Name: "slack-bot", Env: "SLACK_BOT_TOKEN", Hosts: []string{"slack.com", "files.slack.com"}}
	held := func(secrets ...msb.Secret) msb.Record {
		return msb.Record{Name: "ada", Inspected: true, Secrets: secrets}
	}
	for name, c := range map[string]struct {
		record msb.Record
		want   map[string]string
	}{
		"declared, hosts in another order": {held(msb.Secret{Env: "MODEL_API_KEY", Hosts: []string{"api.example.com"}},
			msb.Secret{Env: "SLACK_BOT_TOKEN", Hosts: []string{"files.slack.com", "slack.com"}}), map[string]string{"model": "", "slack-bot": ""}},
		"missing": {held(msb.Secret{Env: "MODEL_API_KEY", Hosts: []string{"api.example.com"}}),
			map[string]string{"model": "", "slack-bot": "not_declared_to_the_vm"}},
		"other hosts": {held(msb.Secret{Env: "MODEL_API_KEY", Hosts: []string{"api.example.com", "example.org"}},
			msb.Secret{Env: "SLACK_BOT_TOKEN", Hosts: []string{"slack.com"}}),
			map[string]string{"model": "declared_for_other_hosts", "slack-bot": "declared_for_other_hosts"}},
		"extra variable": {held(msb.Secret{Env: "MODEL_API_KEY", Hosts: []string{"api.example.com"}},
			msb.Secret{Env: "SLACK_BOT_TOKEN", Hosts: []string{"slack.com", "files.slack.com"}}, msb.Secret{Env: "OTHER_KEY", Hosts: []string{"example.org"}}),
			map[string]string{"model": "", "slack-bot": "", "OTHER_KEY": "declared_to_the_vm_without_a_service"}},
		"uninspected VM": {msb.Record{Name: "ada", Secrets: []msb.Secret{{Env: "MODEL_API_KEY", Hosts: []string{"api.example.com"}}}},
			map[string]string{"model": "vm_unreadable", "slack-bot": "vm_unreadable"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := SecretProblems(c.record, []secret.Service{model, slack})
			if len(got) != len(c.want) {
				t.Fatalf("problems %v, want %v", got, c.want)
			}
			for key, want := range c.want {
				if problem, listed := got[key]; !listed || problem != want {
					t.Errorf("%s: %q (listed %v), want %q", key, problem, listed, want)
				}
			}
		})
	}
	// The comparison leaves the service's and the VM's host lists as they were.
	if SecretProblems(held(msb.Secret{Env: "SLACK_BOT_TOKEN", Hosts: []string{"slack.com", "files.slack.com"}}), []secret.Service{slack}); slack.Hosts[0] != "slack.com" {
		t.Fatal("the service's hosts were sorted in place")
	}
}
