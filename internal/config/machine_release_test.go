//go:build !dev

package config

import (
	"os"
	"strings"
	"testing"
)

// A release shares its settings file with the dev build: the dev build's setting stops nothing
// and is kept, but a release has no such setting.
func TestAReleasePassesOverTheDevBuildsSetting(t *testing.T) {
	path := isolate(t)
	writeFile(t, path, `{"watch-kits": "helper,writer"}`)
	if _, err := LoadMachine(); err != nil {
		t.Fatal(err)
	}
	if err := Set("timezone", "UTC"); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `"watch-kits": "helper,writer"`) {
		t.Fatalf("not kept: %s", data)
	}
	if err := Set("watch-kits", "helper"); err == nil {
		t.Fatal("a release took the dev build's setting")
	}
}
