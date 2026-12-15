// Package guard holds the host's maintenance locks. Coordination happens only through shared
// state on disk (the lock file), never through shared code, so other tools on the same host
// that lock the same file keep working beside troupe.
package guard

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// Paths are the shared host state the guard uses. Default fills them for the host user.
type Paths struct {
	// Pairs holds the host-wide maintenance lock.
	Pairs string
}

// Default returns the standard paths under the user's home, overridable for tests and other
// layouts through TROUPE_PAIRS_DIR.
func Default() Paths {
	home, _ := os.UserHomeDir()
	paths := Paths{Pairs: filepath.Join(home, ".local/state/sandbox-pairs")}
	if dir := os.Getenv("TROUPE_PAIRS_DIR"); dir != "" {
		paths.Pairs = dir
	}
	return paths
}

// Lock is the held host-wide maintenance lock. Keep it referenced until done: Release frees
// it, and so does process exit, but Go also closes an unreferenced file, which frees it early.
type Lock struct {
	file *os.File
}

// ErrBusy means another maintenance workflow on this host holds the lock.
var ErrBusy = errors.New("another maintenance workflow is active")

// Acquire takes the host-wide maintenance lock without waiting: flock(2) on the same file every
// tool on this host locks, so they exclude each other.
func Acquire(paths Paths) (*Lock, error) {
	return AcquireFile(filepath.Join(paths.Pairs, "maintenance.lock"))
}

// AcquireFile takes an exclusive flock(2) on path without waiting, creating it (and its folder,
// private to the user) when missing. ErrBusy means another process holds it.
func AcquireFile(path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return &Lock{file: file}, nil
}

// Release frees the lock.
func (l *Lock) Release() error {
	return l.file.Close()
}
