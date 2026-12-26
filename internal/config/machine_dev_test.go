//go:build dev

package config

import (
	"strings"
	"testing"
)

func TestWatchKits(t *testing.T) {
	isolate(t)
	if kits, err := WatchKits(); kits != nil || err != nil {
		t.Fatalf("unset: %v %v", kits, err)
	}
	for _, bad := range []string{"", "a,", "a, b", "a,a", "../a", "A", "a/b"} {
		if err := Set("watch-kits", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := Set("watch-kits", "helper,writer-2"); err != nil {
		t.Fatal(err)
	}
	if kits, err := WatchKits(); err != nil || strings.Join(kits, " ") != "helper writer-2" {
		t.Fatalf("%v %v", kits, err)
	}
}
