//go:build dev

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/starknet-innovation/troupe/internal/published"
)

// troupe harvest takes only an agent troupe created: any other name is blocked before msb runs.
func TestHarvestNeedsAnAgentTroupeCreated(t *testing.T) {
	_, bin := home(t)
	code, out, errs := run("harvest", "nobody")
	if code != 1 || !strings.Contains(out+errs, "unregistered_or_unresolvable_agent") || msbCalls(bin) != "" {
		t.Fatalf("exit %d: %s%s\n%s", code, out, errs, msbCalls(bin))
	}
}

// The dev build says so in its version line, which hermes-agents' scripts check.
func TestTheDevBuildSaysSo(t *testing.T) {
	if _, out, _ := run("version"); !strings.HasSuffix(out, " (dev build)\n") {
		t.Fatalf("version %q", out)
	}
}

// troupe kit label checks a kit's source and prints the label create reads back; the example
// kit is a publishable one. A kit create would refuse prints nothing and exits 1.
func TestKitLabelPrintsTheLabelCreateReads(t *testing.T) {
	code, out, errs := run("kit", "label", "../../examples/kit")
	if code != 0 || errs != "" || strings.Count(out, "\n") != 1 {
		t.Fatalf("exit %d, out %q, err %q", code, out, errs)
	}
	kit, err := published.DecodeLabel(out)
	if err != nil || kit.Format != published.Format || kit.Defaults.CPUs != 4 || len(kit.Settings) != 1 || len(kit.Services) != 3 {
		t.Fatalf("%+v, %v", kit, err)
	}
	broken := t.TempDir()
	os.MkdirAll(filepath.Join(broken, "troupe"), 0o755)
	os.WriteFile(filepath.Join(broken, "troupe/defaults.json"), []byte(`{"cpus":4,"memory_gib":6,"root_gib":50,"docker_gib":10}`), 0o644)
	os.WriteFile(filepath.Join(broken, "troupe/services.json"), []byte(`{"services":[{"name":"model","prompt":"M","requierd":true,"env":"MODEL_API_KEY","hosts":["api.example.com"]}]}`), 0o644)
	code, out, errs = run("kit", "label", broken)
	if code != 1 || out != "" || !strings.Contains(errs, "requierd") {
		t.Fatalf("exit %d, out %q, err %q", code, out, errs)
	}
	if code, _, errs := run("kit", "label"); code != 2 || !strings.Contains(errs, "one kit folder") {
		t.Fatalf("exit %d: %s", code, errs)
	}
}

// Listing and showing agents are list and show, in every build: agents keeps only the
// maintainer's two.
func TestAgentsNoLongerListsOrShows(t *testing.T) {
	home(t)
	for _, action := range []string{"list", "show"} {
		if code, _, errs := run("agents", action, "--json"); code != 2 || !strings.Contains(errs, "agents "+action+" is now troupe "+action) {
			t.Errorf("agents %s: exit %d: %s", action, code, errs)
		}
	}
}
