package cli

import (
	"strings"
	"testing"
)

// An agent whose kit has no WhatsApp is told so, and its VM is never touched.
func TestWhatsAppLinkNeedsAKitWithWhatsApp(t *testing.T) {
	h, bin := home(t)
	publishedAgent(t, h)
	if code, _, errs := run("whatsapp", "link", "jane"); code != 1 || !strings.Contains(errs, "Jane has no WhatsApp") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if calls := msbCalls(bin); strings.Contains(calls, "exec") {
		t.Fatalf("ran in the VM: %s", calls)
	}
	for _, args := range [][]string{{"whatsapp"}, {"whatsapp", "jane"}, {"whatsapp", "link"}} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}
