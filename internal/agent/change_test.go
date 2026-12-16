package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/secret"
)

var (
	sizesNow    = Sizes{CPUs: 2, MemoryGiB: 4, RootGiB: 20, DockerGiB: 5}
	sizesBigger = Sizes{CPUs: 4, MemoryGiB: 8, RootGiB: 20, DockerGiB: 5}
)

// resize runs a resize whose record callback notes what msb held and what had been called when
// it ran.
func resize(h *host, from, to Sizes) (recorded *string, err error) {
	recorded = new(string)
	err = h.agent.Resize(h.ctx, from, to, func() error {
		*recorded = strings.TrimSpace(h.read("sizes-ada")) + "\n" + h.calls()
		return nil
	})
	return recorded, err
}

func TestResizeChangesTheStoppedVMInPlaceAndStartsItAgain(t *testing.T) {
	h := newHost(t)
	recorded, err := resize(h, sizesNow, sizesBigger)
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, h.lines(), h.calls())
	}
	// The root disk is unchanged, so it is not named: msb would otherwise try to resize it.
	if !h.has("msb modify ada --cpus 4 --max-cpus 4 --memory 8G --max-memory 8G") {
		t.Fatalf("calls:\n%s", h.calls())
	}
	h.order("job drain engage", "systemctl stop hermes-vm@ada.service", "msb stop --timeout 100 ada", "msb modify ada",
		"systemctl start hermes-vm@ada.service", "job ready --platform slack", "job storage")
	if strings.Contains(h.calls(), "MODIFIED A VM THAT IS NOT STOPPED") || strings.Contains(h.calls(), "msb remove") || strings.Contains(h.calls(), "msb create") {
		t.Fatalf("calls:\n%s", h.calls())
	}
	// The record is written only once msb holds the new sizes, and before the agent starts again.
	if !strings.HasPrefix(*recorded, "4 8192\n") || !strings.Contains(*recorded, "msb modify ada") || strings.Contains(*recorded, "systemctl start hermes-vm@") {
		t.Fatalf("the record was written with msb holding:\n%s", *recorded)
	}
	// The running VM is asked whether it sees its sizes, the disks included.
	if got, want := h.request("storage"), `{"cpus":4,"docker_gib":5,"memory_gib":8,"root_gib":20,"runtime_mounts":["/.msb"]}`; got != want {
		t.Fatalf("storage request %s", got)
	}
	if !strings.Contains(h.out.String(), "Ada resize: ok in 0s. Done; the VM runs with its new sizes and both disks kept what they held.") {
		t.Fatalf("output:\n%s", h.lines())
	}
}

func TestResizeNamesTheRootDiskOnlyWhenItGrows(t *testing.T) {
	h := newHost(t)
	to := sizesBigger
	to.RootGiB = 40
	if _, err := resize(h, sizesNow, to); err != nil {
		t.Fatalf("%v\n%s", err, h.calls())
	}
	if !h.has("msb modify ada --cpus 4 --max-cpus 4 --memory 8G --max-memory 8G --root-disk 40G") {
		t.Fatalf("calls:\n%s", h.calls())
	}
	if got := h.request("storage"); !strings.Contains(got, `"root_gib":40`) {
		t.Fatalf("storage request %s", got)
	}
}

// A stopped agent is resized without being started: nothing is drained, booted or asked.
func TestResizeLeavesAStoppedAgentStopped(t *testing.T) {
	h := newHost(t)
	h.stopped()
	recorded, err := resize(h, sizesNow, sizesBigger)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.calls())
	}
	if !h.has("msb modify ada --cpus 4 --max-cpus 4 --memory 8G --max-memory 8G") || !strings.HasPrefix(*recorded, "4 8192\n") {
		t.Fatalf("calls:\n%s", h.calls())
	}
	for _, step := range []string{"job", "guest", "BOOTED", "systemctl start", "systemctl stop", "msb stop", "msb start"} {
		if strings.Contains(h.calls(), step) {
			t.Fatalf("%q ran for a stopped agent:\n%s", step, h.calls())
		}
	}
	if !strings.Contains(h.read("vms"), "ada old Stopped") || !strings.Contains(h.out.String(), "Done; the stopped VM has its new sizes and starts with them") {
		t.Fatalf("vms:\n%s\noutput:\n%s", h.read("vms"), h.lines())
	}
}

// Whatever goes wrong with the change, the record is not written and an agent that was up is
// started again with the sizes it had.
func TestAFailedResizeWritesNoRecordAndStartsTheAgentAgain(t *testing.T) {
	for plant, want := range map[string]string{"fail-modify": "vm_modify_failed", "modify-forgets": "sizes_not_recorded_by_msb"} {
		t.Run(plant, func(t *testing.T) {
			h := newHost(t)
			h.write(plant, "")
			recorded, err := resize(h, sizesNow, sizesBigger)
			if failureClass(err) != want || *recorded != "" {
				t.Fatalf("err %v recorded %q", err, *recorded)
			}
			h.order("msb modify ada", "systemctl start hermes-vm@ada.service", "job ready")
			if strings.Contains(h.calls(), "job storage") || strings.TrimSpace(h.read("sizes-ada")) != "2 4096" {
				t.Fatalf("calls:\n%s", h.calls())
			}
		})
	}
}

func TestResizeRefusesBeforeTheVMStops(t *testing.T) {
	h := newHost(t)
	h.write("drain-1.json.exit", "1")
	recorded, err := resize(h, sizesNow, sizesBigger)
	if failureClass(err) != "drain_failed; the agent is still running" || *recorded != "" {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(h.calls(), "systemctl stop") || strings.Contains(h.calls(), "msb modify") || strings.Contains(h.calls(), "msb stop") {
		t.Fatalf("stopped or changed the VM after a failed drain:\n%s", h.calls())
	}
	h = newHost(t)
	h.vms("grace g Stopped")
	if _, err := resize(h, sizesNow, sizesBigger); failureClass(err) != "vm_missing" || strings.Contains(h.calls(), "msb modify") {
		t.Fatalf("no VM: %v\n%s", err, h.calls())
	}
	h = newHost(t)
	h.write("fail-unit-stop", "")
	if _, err := resize(h, sizesNow, sizesBigger); failureClass(err) != "vm_unit_stop_failed" || !h.has("job drain cancel") || strings.Contains(h.calls(), "msb modify") {
		t.Fatalf("unit stop: %v\n%s", err, h.calls())
	}
	h = newHost(t)
	h.vmProcess()
	if _, err := resize(h, sizesNow, sizesBigger); failureClass(err) != "vm_still_running" || strings.Contains(h.calls(), "msb modify") {
		t.Fatalf("a VM process left: %v\n%s", err, h.calls())
	}
}

// The sizes msb holds are also read in the running VM; a VM that does not see them fails the
// resize after its record was written, as msb does hold them.
func TestResizeChecksTheSizesInTheRunningVM(t *testing.T) {
	h := newHost(t)
	h.write("answer-storage", `{"status": "failed", "class": "root_disk_size_mismatch"}`)
	h.write("exit-storage", "1")
	recorded, err := resize(h, sizesNow, sizesBigger)
	if failureClass(err) != "sizes_not_seen_in_the_vm: root_disk_size_mismatch" || *recorded == "" {
		t.Fatalf("err %v recorded %q", err, *recorded)
	}
}

func TestResizeReportsARecordThatCouldNotBeWritten(t *testing.T) {
	h := newHost(t)
	err := h.agent.Resize(context.Background(), sizesNow, sizesBigger, func() error { return errors.New("disk full") })
	if !strings.HasPrefix(failureClass(err), "the VM has its new sizes, but the agent's record could not be written: disk full") {
		t.Fatalf("err %v", err)
	}
	// The agent is started again all the same.
	h.order("msb modify ada", "systemctl start hermes-vm@ada.service")
}

var (
	modelKey = secret.Service{Name: "model", Env: "MODEL_API_KEY", Hosts: []string{"api.example.com"}}
	botKey   = secret.Service{Name: "slack-bot", Env: "SLACK_BOT_TOKEN", Hosts: []string{"slack.com", "files.slack.com"}}
)

// rekeyHost is ada with her model key declared to her VM.
func rekeyHost(t *testing.T) *host {
	h := newHost(t)
	h.write("secrets-ada", "MODEL_API_KEY api.example.com\n")
	return h
}

// msb reads keys when a VM starts: a rotated key reaches a running agent by a restart through
// its unit, after its work finished. Nothing is declared again.
func TestRekeyRestartsARunningAgentThroughItsUnit(t *testing.T) {
	h := rekeyHost(t)
	if err := h.agent.Rekey(context.Background(), modelKey); err != nil {
		t.Fatalf("%v\n%s", err, h.calls())
	}
	h.order("job drain engage", "systemctl stop hermes-vm@ada.service", "systemctl start hermes-vm@ada.service", "job ready --platform slack")
	if strings.Contains(h.calls(), "msb modify") || strings.Contains(h.calls(), "msb start") {
		t.Fatalf("calls:\n%s", h.calls())
	}
	if !strings.Contains(h.out.String(), "The VM uses the stored key from this start on") {
		t.Fatalf("output:\n%s", h.lines())
	}
	h = rekeyHost(t)
	h.write("drain-1.json.exit", "1")
	if err := h.agent.Rekey(context.Background(), modelKey); failureClass(err) != "drain_failed; the agent is still running" || strings.Contains(h.calls(), "systemctl stop") {
		t.Fatalf("failed drain: %v\n%s", err, h.calls())
	}
}

// A service the VM does not have, or has for other hosts, is declared on the stopped VM by
// variable and hosts; the key itself is no argument.
func TestRekeyDeclaresAServiceTheVMLacks(t *testing.T) {
	for name, held := range map[string]string{"lacking": "MODEL_API_KEY api.example.com\n",
		"for other hosts": "MODEL_API_KEY api.example.com\nSLACK_BOT_TOKEN slack.com\n"} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.write("secrets-ada", held)
			if err := h.agent.Rekey(context.Background(), botKey); err != nil {
				t.Fatalf("%v\n%s", err, h.calls())
			}
			h.order("job drain engage", "systemctl stop hermes-vm@ada.service", "msb modify ada --secret SLACK_BOT_TOKEN:passthrough=*@slack.com,files.slack.com\n",
				"systemctl start hermes-vm@ada.service", "job ready")
			if strings.Contains(h.calls(), "MODIFIED A VM THAT IS NOT STOPPED") || !strings.Contains(h.read("secrets-ada"), "SLACK_BOT_TOKEN slack.com,files.slack.com\n") {
				t.Fatalf("calls:\n%s\nsecrets:\n%s", h.calls(), h.read("secrets-ada"))
			}
		})
	}
	// A stopped agent's VM gets the service and stays stopped.
	h := rekeyHost(t)
	h.stopped()
	if err := h.agent.Rekey(context.Background(), botKey); err != nil || !h.has("msb modify ada --secret SLACK_BOT_TOKEN:passthrough=*@slack.com,files.slack.com") {
		t.Fatalf("%v\n%s", err, h.calls())
	}
	for _, step := range []string{"job", "BOOTED", "systemctl start", "systemctl stop", "msb stop"} {
		if strings.Contains(h.calls(), step) {
			t.Fatalf("%q ran for a stopped agent:\n%s", step, h.calls())
		}
	}
	// A declaration msb refuses is reported, and an agent that was up is started again.
	h = rekeyHost(t)
	h.write("fail-modify", "")
	err := h.agent.Rekey(context.Background(), botKey)
	if failureClass(err) != "vm_modify_failed; the key is stored, the VM does not have the service" {
		t.Fatalf("err %v", err)
	}
	h.order("msb modify ada", "systemctl start hermes-vm@ada.service", "job ready")
}

// A stopped VM that has the service reads the key at its next start, and an agent with no VM
// yet gets it declared by its creation: neither is touched.
func TestRekeyChangesNothingWhenTheNextStartReadsTheKey(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(h *host)
		says    string
	}{
		"stopped, declared": {func(h *host) { h.stopped() }, "Stored; the stopped VM reads it at its next start"},
		"no VM yet":         {func(h *host) { h.vms("grace g Stopped") }, "Stored; the agent's VM does not exist yet, and its creation declares the key"},
	} {
		t.Run(name, func(t *testing.T) {
			h := rekeyHost(t)
			c.prepare(h)
			if err := h.agent.Rekey(context.Background(), modelKey); err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(strings.TrimSpace(h.calls()), "\n") {
				if !strings.HasPrefix(line, "sudo -n true") && line != "sudo -v" {
					t.Fatalf("changed something: %q\n%s", line, h.calls())
				}
			}
			if !strings.Contains(h.out.String(), c.says) {
				t.Fatalf("output:\n%s", h.lines())
			}
		})
	}
	h := rekeyHost(t)
	h.write("ls.json", "nope")
	if err := h.agent.Rekey(context.Background(), modelKey); failureClass(err) != "inventory_unreadable; the key is stored" {
		t.Fatalf("err %v", err)
	}
}

// An agent that was up is up again however a change ends once its stop began: its unit active,
// its VM running, its gateway up and no drain left.
func TestAnAgentIsUpAgainHoweverAChangeEnds(t *testing.T) {
	cases := map[string]func(h *host){
		"the unit's stop fails":         func(h *host) { h.write("fail-unit-stop-once", "") },
		"a Ctrl+C during the stop":      func(h *host) { h.interruptAt("systemctl stop hermes-vm@") },
		"a Ctrl+C in the wait":          func(h *host) { h.interruptAt("msb stop") },
		"a Ctrl+C during the change":    func(h *host) { h.interruptAt("msb modify") },
		"the VM outlives the wait once": func(h *host) { h.write("survives-stops", "2") },
		"the first start fails":         func(h *host) { h.write("fail-unit-start-once", "") },
	}
	for title, plant := range cases {
		t.Run(title, func(t *testing.T) {
			h := newHost(t)
			plant(h)
			if _, err := resize(h, sizesNow, sizesBigger); err == nil {
				t.Fatal("passed")
			}
			if !strings.Contains(h.read("vms"), "ada old Running") || strings.TrimSpace(h.read("unit-hermes-vm@ada.service")) != "active" ||
				!strings.Contains(h.read("gw"), "ActiveState=active") {
				t.Fatalf("the agent was left down:\n%s\ncalls:\n%s", h.read("vms"), h.calls())
			}
			if strings.Contains(h.calls(), "BOOT") || !strings.Contains(h.out.String(), "Ada is starting again") {
				t.Fatalf("calls:\n%s\noutput:\n%s", h.calls(), h.lines())
			}
		})
	}
}

// When even that start fails, the operator is told what to run.
func TestAnAgentThatCannotBeStartedAgainIsNamed(t *testing.T) {
	h := newHost(t)
	h.write("fail-unit-start", "")
	if _, err := resize(h, sizesNow, sizesBigger); failureClass(err) != "vm_unit_start_failed" || !strings.Contains(h.lines(), "Run: troupe start ada") {
		t.Fatalf("err %v\n%s", err, h.lines())
	}
}
