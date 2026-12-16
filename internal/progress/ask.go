package progress

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// Bold cyan, and back to the terminal's own color.
const (
	askColor = "\x1b[1;36m"
	noColor  = "\x1b[0m"
)

// Ask prints a question the operator must answer, in a color no other line has, so it is plain
// that troupe is waiting. What is typed after it keeps the terminal's own color. A file, a pipe,
// a terminal without colors (TERM unset or dumb) and an operator who set NO_COLOR get plain text.
func Ask(w io.Writer, question string) {
	if !colors(w) {
		fmt.Fprint(w, question)
		return
	}
	text := strings.TrimRight(question, " ")
	fmt.Fprint(w, askColor+text+noColor+question[len(text):])
}

func colors(w io.Writer) bool {
	file, ok := w.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
