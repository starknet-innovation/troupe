// Package msb runs microsandbox's CLI, the one program troupe's VMs run under. There is no
// daemon: every VM is one "msb machine" process, and every call has a deadline.
package msb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Runner calls msb, appending native output to Log.
type Runner struct {
	// Log receives every call's stderr, and its stdout unless the caller captures it.
	Log string
	// Binary is the msb executable; tests point it at a fake.
	Binary string
	// Detached runs msb in its own process group, so a Ctrl+C at the terminal cannot reach
	// it: cleanup calls (clearing a drain) must finish even when the operator presses it again.
	Detached bool
}

// Call is one msb invocation.
type Call struct {
	Args    []string
	Stdin   io.Reader
	Timeout time.Duration
	// Private keeps stdout out of the log (only its size is noted): guest answers can carry
	// the agent's files and session prompts.
	Private bool
	// Stdout, when set, receives stdout as it streams (an archive), unbuffered and unlogged.
	Stdout io.Writer
	// Keys are an agent's keys as VARIABLE=key, for the calls that take them from their
	// environment (create, start, and modify with a secret); they are never logged.
	Keys []string
	// File is handed to msb as its file descriptor 3 (InputFile names it).
	File *os.File
	// Limit caps stdout in bytes; past it the call is stopped and fails with ErrTooLarge.
	// Zero means MaxAnswer for a buffered call; a streamed call must set its own.
	Limit int64
}

// InputFile is the path msb opens Call.File at.
const InputFile = "/proc/self/fd/3"

// MaxAnswer caps a buffered call's stdout: guest jobs and msb listings answer in one short JSON
// document. Decoding inflates JSON many times over in memory, so the cap stays small; the one
// job that returns files (update read) sets its own.
const MaxAnswer = 1 << 20

// ErrTooLarge means a call's stdout passed its limit, so the call was stopped: the VM on the
// other end is the agent's and must not be able to fill the host's memory or disk.
var ErrTooLarge = errors.New("msb output larger than allowed")

// ErrTimeout means msb did not finish before its deadline.
var ErrTimeout = errors.New("msb timed out")

// Program is the executable the runner calls: Binary when set, else this machine's msb.
func (r Runner) Program() string {
	if r.Binary != "" {
		return r.Binary
	}
	return Program()
}

// Program is msb: the one on PATH, else the user's own ~/.local/bin/msb, where a build
// installed without root lives and which a systemd unit's PATH does not include.
func Program() string {
	if found, err := exec.LookPath("msb"); err == nil {
		return found
	}
	if home, err := os.UserHomeDir(); err == nil {
		own := filepath.Join(home, ".local", "bin", "msb")
		if info, err := os.Stat(own); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return own
		}
	}
	return "msb"
}

// Installed reports whether msb can be run at all.
func Installed() bool {
	_, err := exec.LookPath(Program())
	return err == nil
}

// Home is where troupe keeps microsandbox's state (VM disks, the image cache), apart from any
// microsandbox the user runs by hand: $TROUPE_MSB_HOME, else ~/.troupe/msb. It is not under
// ~/.local/share with troupe's other data: msb refuses a state folder any ancestor of which,
// below the home folder, another account could write to, and ~/.local is commonly
// group-writable (a 0002 umask makes it so). ~/.troupe is troupe's own, made private.
func Home() string {
	if home := os.Getenv("TROUPE_MSB_HOME"); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".troupe", "msb")
}

// Scratch is a new empty file on Home's disk that no folder lists: it is gone when this process
// and the ones it hands it to have closed it, however they end.
func Scratch() (*os.File, error) {
	dir := filepath.Dir(Home())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, ".scratch-") // 0600
	if err != nil {
		return nil, err
	}
	return file, os.Remove(file.Name())
}

// ensureHome makes the folder Home is in, private to the user, before msb is called. A folder
// that is already there is left as it is: if it is not private, msb says so.
func ensureHome() error {
	if os.Getenv("TROUPE_MSB_HOME") != "" {
		return nil
	}
	return os.MkdirAll(filepath.Dir(Home()), 0o700)
}

// passed are the variables of the caller's environment an msb call gets: what finds the user's
// home, programs and runtime folder, and how text is shown. msb reads a secret's value from the
// variable of its name whenever it starts a VM, so the rest of the operator's environment (a
// GH_TOKEN exported in their shell) must never reach it.
var passed = map[string]bool{"HOME": true, "PATH": true, "USER": true, "LOGNAME": true, "LANG": true,
	"TERM": true, "XDG_RUNTIME_DIR": true}

// KeyEnv is the environment of an msb call: the passed variables, troupe's MSB_HOME, a temporary
// folder in memory, and an agent's keys for the calls that take them (nil for every other). msb
// writes the VM's launch configuration, keys included, to a temporary file it has already
// unlinked; in /dev/shm that file is in memory.
func KeyEnv(keys []string) []string {
	env := []string{"MSB_HOME=" + Home(), "TMPDIR=/dev/shm"}
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); passed[name] || strings.HasPrefix(name, "LC_") {
			env = append(env, v)
		}
	}
	return append(env, keys...)
}

// Guest is a command to run in a VM; User and Workdir are the image's when empty.
type Guest struct {
	Name, User, Workdir string
	Command             []string
}

func (g Guest) args(tty bool) []string {
	args := []string{"exec"}
	if g.Workdir != "" {
		args = append(args, "--workdir", g.Workdir)
	}
	if g.User != "" {
		args = append(args, "--user", g.User)
	}
	if tty {
		args = append(args, "--tty")
	}
	return append(append(args, g.Name, "--"), g.Command...)
}

// ErrNotRunning means a command was not run because its VM is not running.
var ErrNotRunning = errors.New("the VM is not running")

// running fails with ErrNotRunning unless msb lists the VM as running. msb exec boots a stopped
// VM, outside its unit and without its keys, so every exec asks this first. (A VM that stops
// between the two is refused by msb itself when it has a secret: its variable is not set.)
func (r Runner) running(ctx context.Context, name string) error {
	records, err := r.list(ctx)
	if err != nil {
		return err
	}
	if records[name].Status != "running" {
		return ErrNotRunning
	}
	return nil
}

// Exec runs a command in a running VM and returns its stdout, never logged. It is the only way
// troupe runs anything in a VM, with Attach.
func (r Runner) Exec(ctx context.Context, g Guest, call Call) ([]byte, error) {
	if err := r.running(ctx, g.Name); err != nil {
		return nil, err
	}
	call.Args, call.Private = g.args(false), true
	return r.Output(ctx, call)
}

// Attach runs a command in a running VM on the operator's terminal, until it ends.
func (r Runner) Attach(ctx context.Context, g Guest, stdin, stdout, stderr *os.File) error {
	if err := r.running(ctx, g.Name); err != nil {
		return err
	}
	// No context: the operator's Ctrl+C belongs to the command (the terminal is raw).
	cmd := exec.Command(r.Program(), g.args(true)...)
	cmd.Env = KeyEnv(nil)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}

// Output runs the call under its deadline and output cap and returns its stdout. The log shows
// the arguments, never the environment.
func (r Runner) Output(ctx context.Context, call Call) ([]byte, error) {
	if err := os.MkdirAll(filepath.Dir(r.Log), 0o700); err != nil {
		return nil, err
	}
	log, err := os.OpenFile(r.Log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	fmt.Fprintf(log, "$ msb %q\n", call.Args)
	if err := ensureHome(); err != nil {
		fmt.Fprintf(log, "not run: %v\n", err)
		return nil, err
	}
	logw := LogWriter(log)
	timeout := call.Timeout
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	limit := call.Limit
	if limit == 0 {
		limit = MaxAnswer
	}
	var tooLarge bool
	cmd := exec.CommandContext(ctx, r.Program(), call.Args...)
	// On the deadline ask politely, then kill after ten seconds, as timeout -k 10 did.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	cmd.Stdin = call.Stdin
	cmd.Env = KeyEnv(call.Keys)
	if call.File != nil {
		cmd.ExtraFiles = []*os.File{call.File}
	}
	if r.Detached {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	var stdout bytes.Buffer
	var sink io.Writer = io.MultiWriter(&stdout, logw)
	if call.Private {
		sink = &stdout
	}
	if call.Stdout != nil {
		sink = call.Stdout
	}
	cmd.Stdout = &limited{w: sink, left: limit, over: func() { tooLarge = true; cancel() }}
	cmd.Stderr = logw
	err = cmd.Run()
	if tooLarge {
		fmt.Fprintf(log, "stopped: stdout passed %d bytes\n", limit)
		return nil, ErrTooLarge
	}
	if call.Private {
		fmt.Fprintf(log, "stdout: %d bytes, not logged\n", stdout.Len())
	}
	if ctx.Err() == context.DeadlineExceeded {
		fmt.Fprintf(log, "timed out after %s\n", timeout)
		return stdout.Bytes(), ErrTimeout
	}
	if err != nil {
		fmt.Fprintf(log, "exit: %v\n", err)
		return stdout.Bytes(), fmt.Errorf("msb %s: %w", call.Args[0], err)
	}
	return stdout.Bytes(), nil
}

// limited passes at most left bytes to w, then calls over once and refuses the rest.
type limited struct {
	w    io.Writer
	left int64
	over func()
	done bool
}

func (l *limited) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		if !l.done {
			l.done = true
			l.over()
		}
		return 0, ErrTooLarge
	}
	l.left -= int64(len(p))
	return l.w.Write(p)
}

// MaxLog caps one log file, and MaxCallLog what one call may add to it: past them, output from
// the VM is dropped rather than filling the disk, and one flood cannot crowd out later calls.
const (
	MaxLog     = 256 << 20
	MaxCallLog = 1 << 20
)

// LogWriter writes VM output into a private log with control characters escaped (so reading
// the log cannot drive the terminal), up to MaxCallLog and never past MaxLog.
func LogWriter(file *os.File) io.Writer {
	size := int64(0)
	if info, err := file.Stat(); err == nil {
		size = info.Size()
	}
	left := MaxLog - size
	if left > MaxCallLog {
		left = MaxCallLog
	}
	return &logWriter{file: file, left: left}
}

type logWriter struct {
	mu   sync.Mutex // stdout and stderr may share one writer from two goroutines
	file *os.File
	left int64
}

func (l *logWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.left <= 0 {
		return len(p), nil
	}
	// Only printable ASCII, newlines and tabs pass: every other byte, including every byte of
	// UTF-8 text (whose continuation bytes are C1 controls to an 8-bit terminal), is escaped.
	var out bytes.Buffer
	for _, b := range p {
		if (b >= 0x20 && b < 0x7f) || b == '\n' || b == '\t' {
			out.WriteByte(b)
		} else {
			fmt.Fprintf(&out, "\\x%02x", b)
		}
	}
	data := out.Bytes()
	if int64(len(data)) > l.left {
		data = data[:l.left]
	}
	l.left -= int64(len(data))
	l.file.Write(data)
	return len(p), nil
}
