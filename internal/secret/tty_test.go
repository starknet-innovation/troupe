package secret

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// pty opens a pseudo terminal: the test types on master, readHidden reads the terminal.
func pty(t *testing.T) (master, terminal *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no /dev/ptmx")
	}
	var unlock, number int32
	conn, _ := master.SyscallConn()
	conn.Control(func(fd uintptr) {
		syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock)))
		syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCGPTN, uintptr(unsafe.Pointer(&number)))
	})
	terminal, err = os.OpenFile("/dev/pts/"+strconv.Itoa(int(number)), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { terminal.Close(); master.Close() })
	return master, terminal
}

func echoes(t *testing.T, terminal *os.File) bool {
	var state syscall.Termios
	if err := termios(terminal, syscall.TCGETS, &state); err != nil {
		t.Fatal(err)
	}
	return state.Lflag&syscall.ECHO != 0
}

// The secret arrives, is never echoed back, and echo is on again afterwards.
func TestHiddenReadDoesNotEcho(t *testing.T) {
	master, terminal := pty(t)
	go func() {
		time.Sleep(100 * time.Millisecond)
		master.Write([]byte(planted + "\n"))
	}()
	got, err := readHidden(context.Background(), terminal, "Secret: ")
	if err != nil || string(got) != planted {
		t.Fatalf("got %q err %v", got, err)
	}
	if !echoes(t, terminal) {
		t.Fatal("echo was left off")
	}
	master.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	shown := make([]byte, 4096)
	n, _ := master.Read(shown)
	if bytes.Contains(shown[:n], []byte(planted)) {
		t.Fatal("the secret was echoed")
	}
}

// Ctrl+C ends the prompt at once, with echo back on, before the operator types again.
func TestInterruptEndsThePromptAtOnce(t *testing.T) {
	_, terminal := pty(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := readHidden(ctx, terminal, "Secret: ")
	if !errors.Is(err, ErrInterrupted) || time.Since(start) > 2*time.Second {
		t.Fatalf("err %v after %v", err, time.Since(start))
	}
	if !echoes(t, terminal) {
		t.Fatal("echo was left off")
	}
}

// A question stands out on a terminal, and what is typed after it does not; NO_COLOR and a
// terminal without colors keep it plain.
func TestThePromptIsColoredOnATerminal(t *testing.T) {
	for _, c := range []struct{ term, noColor, want string }{
		{"xterm-256color", "", "\x1b[1;36mSecret:\x1b[0m "},
		{"xterm-256color", "1", "Secret: "},
		{"dumb", "", "Secret: "},
		{"", "", "Secret: "},
	} {
		t.Setenv("TERM", c.term)
		t.Setenv("NO_COLOR", c.noColor)
		master, terminal := pty(t)
		go func() {
			time.Sleep(50 * time.Millisecond)
			master.Write([]byte("typed\n"))
		}()
		if _, err := readHidden(context.Background(), terminal, "Secret: "); err != nil {
			t.Fatal(err)
		}
		master.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		shown := make([]byte, 4096)
		n, _ := master.Read(shown)
		if got := string(bytes.TrimRight(shown[:n], "\r\n")); got != c.want {
			t.Errorf("TERM=%q NO_COLOR=%q: %q, want %q", c.term, c.noColor, got, c.want)
		}
	}
}
