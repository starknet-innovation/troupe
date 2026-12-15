package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// operator is the operator's shell: it exports a variable one of the agent's services uses, with
// a value of their own.
func (h *host) operator(t *testing.T) {
	h.write("secrets-ada", "GH_TOKEN api.example.com\n")
	t.Setenv("GH_TOKEN", "the-operators-own")
}

// A VM that powers itself off under a command is never booted by the command's next question:
// msb exec would boot it outside its unit, with whatever the operator's shell exports as its
// keys.
func TestAVMThatStopsUnderACommandIsNeverBooted(t *testing.T) {
	cases := map[string]struct {
		off string
		run func(h *host) error
	}{
		"a drain's next poll": {"drain", func(h *host) error {
			h.drains(busy(1, `"session 2m"`), idle)
			return h.agent.Drain(context.Background(), 60)
		}},
		"a start's readiness": {"ready", func(h *host) error {
			h.write("answer-ready", `{"status": "failed"}`)
			return h.agent.Start(context.Background())
		}},
	}
	for title, c := range cases {
		t.Run(title, func(t *testing.T) {
			h := newHost(t)
			h.operator(t)
			h.write("power-off-"+c.off, "")
			if err := c.run(h); err == nil {
				t.Fatal("passed")
			}
			if strings.Contains(h.calls(), "BOOT") || !strings.Contains(h.read("vms"), "ada old Stopped") {
				t.Fatalf("booted the VM:\n%s", h.calls())
			}
			if strings.Contains(h.lines(), "Could not clear the drain marker") {
				t.Fatalf("a stopped VM has no drain to clear:\n%s", h.lines())
			}
		})
	}
}

// The loops that wait for a VM's services, and the self-test, ask only a running VM.
func TestWaitingForAStoppedVMNeverBootsIt(t *testing.T) {
	for title, run := range map[string]func(a *Agent) error{
		"settled":       func(a *Agent) error { return a.settled(context.Background()) },
		"gateway start": func(a *Agent) error { return a.gatewayStart(context.Background()) },
		"self-test":     func(a *Agent) error { return a.SelfTest(context.Background()) },
	} {
		t.Run(title, func(t *testing.T) {
			h := newHost(t)
			h.operator(t)
			h.stopped()
			if err := run(h.agent); err == nil || strings.Contains(h.calls(), "BOOT") {
				t.Fatalf("err %v calls:\n%s", err, h.calls())
			}
		})
	}
}

// troupe start hands a VM that runs outside its unit to the unit: msb refuses to start a running
// VM, so the unit alone would retry forever.
func TestStartHandsAVMOutsideItsUnitToIt(t *testing.T) {
	h := newHost(t)
	h.write("unit-hermes-vm@ada.service", "failed\n")
	if err := h.agent.Start(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.calls())
	}
	h.order("systemctl stop hermes-vm@ada.service", "systemctl start hermes-vm@ada.service", "systemctl enable hermes-vm@ada.service")
	if strings.Contains(h.calls(), "START OF A RUNNING VM") || strings.TrimSpace(h.read("unit-hermes-vm@ada.service")) != "active" {
		t.Fatalf("calls:\n%s", h.calls())
	}
}

// No wait is endless: a systemctl that never returns is given up.
func TestAHangingSystemctlIsGivenUp(t *testing.T) {
	h := newHost(t)
	was := systemctlWait
	systemctlWait = 50 * time.Millisecond
	t.Cleanup(func() { systemctlWait = was })
	h.write("bin/sudo", "#!/bin/sh\nexec sleep 3\n")
	began := time.Now()
	if err := h.agent.systemctl("stop", h.agent.Unit()); err == nil || time.Since(began) > 2*time.Second {
		t.Fatal(fmt.Sprint(err, " after ", time.Since(began)))
	}
}
