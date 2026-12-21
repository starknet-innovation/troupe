// Package watch is troupe watch's screen: a list of this machine's agents and the selected
// one's live figures. It only draws what it is given: the command hands it a Source, and
// nothing here reads a record, runs msb or changes an agent.
package watch

import (
	"context"
	"strings"
	"time"
	"unicode"
)

// The states that decide how an agent is drawn; any other reads as it is.
const (
	Running = "running"
	Outside = "running outside its unit"
	Stopped = "stopped"
	Damaged = "damaged"
	Failed  = "failed"
)

// Agent is one agent: what troupe show prints, and Live while msb measures its VM.
type Agent struct {
	Name, Display string
	State         string
	// Reason is why a damaged agent cannot be read; the fields below are then empty.
	Reason      string
	AtBoot      bool
	Kit, Hermes string // "helper 1.2.0", "1.0.8"
	Created     string
	CPUs        int
	MemoryGiB   int
	RootGiB     int
	DockerGiB   int
	Services    []string
	NoKeys      []string
	Live        *Live
}

// Live is a running VM's figures at one moment. A size of zero means the figure is unknown.
type Live struct {
	CPU                     float64 // host CPUs kept busy
	CPUs                    int
	MemoryUsed, MemoryLimit uint64
	DiskUsed, DiskSize      uint64
	Uptime                  time.Duration
}

// Snapshot is everything one frame shows.
type Snapshot struct {
	Host    string
	Agents  []Agent
	Machine Machine
	At      time.Time
}

// Machine is the host's figures. A size of zero means the figure is unknown.
type Machine struct {
	Cores int
	// CPUBusy and CPUTotal are the kernel's counters since boot, as read: the share of the
	// CPUs in use is how far they moved between two reads, which the screen works out.
	CPUBusy, CPUTotal      uint64
	MemoryUsed, MemorySize uint64
	// The disk is the filesystem that holds the VMs' disks.
	DiskUsed, DiskSize uint64
}

// Source reads a Snapshot. It is called off the screen's loop, one call at a time.
type Source func(context.Context) Snapshot

// clean makes a snapshot safe to draw: the screen writes text to the terminal as it is, so no
// name or reason may carry a control character (an escape sequence in a record would otherwise
// be the terminal's to obey).
func clean(s Snapshot) Snapshot {
	s.Host = printable(s.Host)
	agents := make([]Agent, len(s.Agents))
	for i, a := range s.Agents {
		a.Name, a.Display, a.State, a.Reason = printable(a.Name), printable(a.Display), printable(a.State), printable(a.Reason)
		a.Kit, a.Hermes, a.Created = printable(a.Kit), printable(a.Hermes), printable(a.Created)
		a.Services, a.NoKeys = printables(a.Services), printables(a.NoKeys)
		if a.Display == "" {
			a.Display = a.Name
		}
		agents[i] = a
	}
	s.Agents = agents
	return s
}

func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || !unicode.IsPrint(r) && r != ' ' {
			return -1
		}
		return r
	}, text)
}

func printables(texts []string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = printable(text)
	}
	return out
}
