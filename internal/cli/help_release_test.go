//go:build !dev

package cli

import (
	"strings"
	"testing"
)

// A release build has no maintainer command and does not call itself a dev build.
func TestAReleaseHasNoMaintainerCommands(t *testing.T) {
	for _, name := range []string{"agents", "budget", "harvest", "kit", "reseed", "recreate", "migrate", "dev"} {
		if code, _, errs := run(name, "--help"); code != 2 || !strings.Contains(errs, "unknown command") {
			t.Errorf("%s: exit %d: %s", name, code, errs)
		}
	}
	if _, out, _ := run("version"); strings.Contains(out, "dev build") {
		t.Fatalf("version %q", out)
	}
}
