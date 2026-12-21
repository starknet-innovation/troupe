package msb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/starknet-innovation/troupe/internal/progress"
)

// Version is the microsandbox this troupe runs its VMs on, and Build the folder it is kept in:
// upstream's version, and the number of our fork's build of it.
const (
	Version = "0.8.5"
	Build   = Version + "-1"
)

// file is one file of the pinned microsandbox: where it is published, and the checksum of what is
// downloaded.
type file struct {
	Name, URL, SHA256 string
	Mode              os.FileMode
}

// pinned is msb, from our fork's release (upstream's code with a patch troupe needs: README,
// "The microsandbox troupe brings"), and the kernel library it loads from its own folder, from
// upstream's. Change the whole pin together. Tests point it at a server of their own.
var pinned = []file{
	{Name: "msb", Mode: 0o755,
		URL:    "https://github.com/barretodavid/microsandbox/releases/download/troupe-v0.8.5-1/msb-linux-x86_64",
		SHA256: "5217e6780bf0963cb0c17d35c125669ace436517aca32ec494253abe26a9f0f2"},
	{Name: "LICENSE", Mode: 0o644,
		URL:    "https://github.com/barretodavid/microsandbox/releases/download/troupe-v0.8.5-1/LICENSE",
		SHA256: "a276ca3381fefb9cde42fccae847856085c76027557d62eee83f057eb6c53433"},
	{Name: "libkrunfw.so.5.6.1", Mode: 0o644,
		URL:    "https://github.com/superradcompany/microsandbox/releases/download/v0.8.5/libkrunfw-linux-x86_64.so",
		SHA256: "2b7ac057570c7b83ea418ddb88e5b6f1767427c3bf341837cc47123fdc83e161"},
}

// maxFile caps one file on disk, whatever a download says it holds.
const maxFile = 1 << 28

// folder holds the microsandbox builds troupe downloaded, one folder each, and current, a link to
// the one in use (for other tools: troupe itself goes by Build). Not under XDG_DATA_HOME: the
// agents' units do not have the user's.
func folder() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "troupe", "msb")
}

// Program is the msb this troupe runs: the pinned build, never another one this machine may have.
// TROUPE_MSB names another, for tests and for trying a build that is not published yet.
func Program() string {
	if program := os.Getenv("TROUPE_MSB"); program != "" {
		return program
	}
	return filepath.Join(folder(), Build, "msb")
}

// installed reports whether every file of the pinned build is there.
func installed() bool {
	for _, f := range pinned {
		info, err := os.Stat(filepath.Join(folder(), Build, f.Name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return false
		}
	}
	return true
}

// Present reports whether the msb this troupe runs is on this machine, for the commands that
// only read and must not download it.
func Present() bool { return os.Getenv("TROUPE_MSB") != "" || installed() }

// Ensure downloads the pinned microsandbox when this machine does not have it. The files are
// checked against the pin in a folder of their own, which is moved into place whole, so a download
// that fails or is cut leaves nothing, and of two at once the first to finish stays.
func Ensure(ctx context.Context) error {
	if os.Getenv("TROUPE_MSB") != "" {
		return nil
	}
	if installed() {
		return point()
	}
	printer := progress.New("This machine")
	printer.Out = os.Stderr // a command's own output may be read by a program
	printer.Print("microsandbox", progress.Started, "Downloading microsandbox "+Version+", which runs the agents' VMs")
	if err := download(ctx); err != nil {
		return fmt.Errorf("microsandbox %s could not be downloaded: %w", Version, err)
	}
	printer.Print("microsandbox", progress.OK, "")
	return point()
}

func download(ctx context.Context) error {
	if err := os.MkdirAll(folder(), 0o700); err != nil {
		return err
	}
	work, err := os.MkdirTemp(folder(), ".download-") // 0700
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for _, f := range pinned {
		if err := f.fetch(ctx, filepath.Join(work, f.Name)); err != nil {
			return fmt.Errorf("%s: %w", f.URL, err)
		}
	}
	if installed() { // another command was faster
		return nil
	}
	if err := os.Rename(work, filepath.Join(folder(), Build)); err == nil || installed() {
		return nil
	}
	// What is there is not whole (files lost from it): it is replaced.
	if err := os.RemoveAll(filepath.Join(folder(), Build)); err != nil {
		return err
	}
	return os.Rename(work, filepath.Join(folder(), Build))
}

// fetch writes the file to path and fails unless what was downloaded has the pin's checksum.
func (f file) fetch(ctx context.Context, path string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New(response.Status)
	}
	sum := sha256.New()
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, f.Mode)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(io.MultiWriter(out, sum), io.LimitReader(response.Body, maxFile)); err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != f.SHA256 {
		return errors.New("the download does not match its checksum")
	}
	// On the disk before the folder is moved into place: a power cut must not leave an empty file.
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

// point makes current name the build in use.
func point() error {
	link := filepath.Join(folder(), "current")
	if to, err := os.Readlink(link); err == nil && to == Build {
		return nil
	}
	// Made in a folder of its own, then moved over the old one: current always names a build.
	work, err := os.MkdirTemp(folder(), ".link-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if err := os.Symlink(Build, filepath.Join(work, "current")); err != nil {
		return err
	}
	return os.Rename(filepath.Join(work, "current"), link)
}
