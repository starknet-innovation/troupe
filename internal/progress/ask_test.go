package progress

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A file, a pipe or a buffer never gets a color code, whatever the environment.
func TestAQuestionIsPlainOffATerminal(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	var buffer bytes.Buffer
	Ask(&buffer, "Continue? [y/N] ")
	path := filepath.Join(t.TempDir(), "out")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	Ask(file, "Continue? [y/N] ")
	file.Close()
	written, _ := os.ReadFile(path)
	if buffer.String() != "Continue? [y/N] " || string(written) != "Continue? [y/N] " {
		t.Fatalf("buffer %q, file %q", buffer.String(), written)
	}
}
