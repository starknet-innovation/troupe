// Package watch is troupe watch's screen: one table with a row for each of this machine's
// agents, and what a build adds to it (the dev build's Labs and kits). It only draws what it is
// given: the command hands it a Source, and nothing here reads a record, runs msb or changes an
// agent.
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

// Agent is one row: an agent, or another VM of this machine. Live is set while msb measures it.
type Agent struct {
	Name  string // as it is shown
	State string
	// Reason is why a damaged agent cannot be read; its other fields are then empty.
	Reason        string
	Type, Version string // the kit it was made from: "helper", "1.2.0"
	Newer         bool   // a newer version of that kit is published
	Live          *Live
}

// Live is a running VM's figures at one moment. A size of zero means the figure is unknown.
type Live struct {
	CPU                     float64 // host CPUs kept busy
	CPUs                    int
	MemoryUsed, MemoryLimit uint64
	DiskUsed, DiskSize      uint64
	// Docker is false for a VM that has no Docker disk. DockerUsed is what the disk's file takes
	// on the host: an estimate.
	Docker                 bool
	DockerUsed, DockerSize uint64
	Uptime                 time.Duration
}

// Kit is one published kit. An empty Version means it could not be read.
type Kit struct {
	Name, Version, Hermes string
	Newer                 bool // a Hermes newer than the kit's is out
}

// Snapshot is everything one frame shows.
type Snapshot struct {
	Host   string
	Agents []Agent
	// Unlisted is why the agents could not be listed; none of them is then here.
	Unlisted string
	// Labs are the VMs that are no agents, and Kits the published kits; nil in a build that does
	// not read them, which leaves their part of the screen out. An empty list is a heading alone.
	Labs         []Agent
	Kits         []Kit
	LatestHermes string // "" while unknown
	// Notices are the problems that belong to no agent, one line each.
	Notices []string
	Machine Machine
	At      time.Time
}

// Machine is the host's figures. A size of zero means the figure is unknown.
type Machine struct {
	// CPUBusy and CPUTotal are the kernel's counters since boot, as read: the share of the
	// CPUs in use is how far they moved between two reads, which the screen works out.
	CPUBusy, CPUTotal      uint64
	MemoryUsed, MemorySize uint64
	// The disk is the filesystem that holds the VMs' disks.
	DiskUsed, DiskSize uint64
	CPUTemp, NVMeTemp  Temp
}

// Temp is one sensor in degrees Celsius. Zero means there is none; Warn is the limit the
// device itself declares, zero when it declares none.
type Temp struct{ C, Warn float64 }

// Source reads a Snapshot. It is called off the screen's loop, one call at a time.
type Source func(context.Context) Snapshot

// clean makes a snapshot safe to draw: the screen writes text to the terminal as it is, so no
// name or reason may carry a control character (an escape sequence in a record would otherwise
// be the terminal's to obey).
func clean(s Snapshot) Snapshot {
	s.Host, s.LatestHermes, s.Unlisted = printable(s.Host), printable(s.LatestHermes), printable(s.Unlisted)
	s.Agents, s.Labs = cleanRows(s.Agents), cleanRows(s.Labs)
	if s.Kits != nil {
		kits := make([]Kit, len(s.Kits))
		for i, k := range s.Kits {
			kits[i] = Kit{Name: printable(k.Name), Version: printable(k.Version), Hermes: printable(k.Hermes), Newer: k.Newer}
		}
		s.Kits = kits
	}
	notices := make([]string, len(s.Notices))
	for i, n := range s.Notices {
		notices[i] = printable(n)
	}
	s.Notices = notices
	return s
}

func cleanRows(rows []Agent) []Agent {
	if rows == nil {
		return nil
	}
	out := make([]Agent, len(rows))
	for i, a := range rows {
		a.Name, a.State, a.Reason = printable(a.Name), printable(a.State), printable(a.Reason)
		a.Type, a.Version = printable(a.Type), printable(a.Version)
		out[i] = a
	}
	return out
}

func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || !unicode.IsPrint(r) && r != ' ' {
			return -1
		}
		return r
	}, text)
}
