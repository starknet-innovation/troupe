package watch

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"
)

// Model is the screen's state. It is a value: Update returns the next one.
type Model struct {
	ctx      context.Context
	source   Source
	interval time.Duration

	snap    Snapshot
	loaded  bool
	reading bool
	width   int
	height  int
	// scroll is how many lines of the agents and Labs are above the screen, when they do not fit.
	scroll int
	// cpu is the share of the machine's CPUs in use between the last two reads, negative while
	// unknown; busy and total are the last read's counters, counted says there was one.
	cpu float64
	// memory and disk are the shares in use, negative while unknown.
	memory, disk float64
	busy, total  uint64
	counted      bool
}

type snapshotMsg Snapshot
type tickMsg struct{}

// New is the screen over source, read again every interval.
func New(ctx context.Context, source Source, interval time.Duration) Model {
	// reading from the start: Init reads, and a tick that comes before that read ends must not
	// start a second one.
	return Model{ctx: ctx, source: source, interval: interval, reading: true, cpu: -1}
}

func (m Model) read() tea.Cmd {
	return func() tea.Msg { return snapshotMsg(m.source(m.ctx)) }
}

func (m Model) tick() tea.Cmd {
	return tea.Tick(m.interval, func(time.Time) tea.Msg { return tickMsg{} })
}

// Init reads the first snapshot and starts the clock.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.read(), m.tick())
}

// Update is the screen's one way to change.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tickMsg:
		// A read still under way (a slow msb) is not doubled: the next tick asks again.
		if m.reading {
			return m, m.tick()
		}
		m.reading = true
		return m, tea.Batch(m.read(), m.tick())
	case snapshotMsg:
		m = m.took(clean(Snapshot(msg)))
	case tea.KeyPressMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "up", "k":
			m.scroll--
		case "down", "j":
			m.scroll++
		}
	}
	// A larger terminal, or a VM that is gone, leaves less to scroll.
	m.scroll = max(min(m.scroll, m.overflow()), 0)
	return m, nil
}

// took is the model with a new snapshot.
func (m Model) took(s Snapshot) Model {
	// A sensor that answered before and does not now is unknown, not absent: it keeps its place.
	for _, t := range []struct {
		now *Temp
		was Temp
	}{{&s.Machine.CPUTemp, m.snap.Machine.CPUTemp}, {&s.Machine.NVMeTemp, m.snap.Machine.NVMeTemp}} {
		if t.now.C == 0 && t.was.C != 0 {
			t.now.C = -1
		}
	}
	// The same for the machine's memory and disk: the size stays, what is in use is not known.
	share := func(used uint64, size *uint64, was uint64) float64 {
		if *size == 0 {
			*size = was
			return -1
		}
		return float64(min(used, *size)) / float64(*size)
	}
	m.memory = share(s.Machine.MemoryUsed, &s.Machine.MemorySize, m.snap.Machine.MemorySize)
	m.disk = share(s.Machine.DiskUsed, &s.Machine.DiskSize, m.snap.Machine.DiskSize)
	m.snap, m.loaded, m.reading = s, true, false
	// Counters that stood still or went backwards (a read that failed, a counter that
	// wrapped) say nothing about this interval.
	m.cpu = -1
	if c := s.Machine; m.counted && c.CPUTotal > m.total && c.CPUBusy >= m.busy {
		m.cpu = min(float64(c.CPUBusy-m.busy)/float64(c.CPUTotal-m.total), 1)
	}
	m.busy, m.total, m.counted = s.Machine.CPUBusy, s.Machine.CPUTotal, s.Machine.CPUTotal > 0
	return m
}

// up reports that the row's VM runs: msb measures it, or its state says so while this read has
// no figures for it.
func (a Agent) up() bool {
	return a.Live != nil || a.State == Running || a.State == Outside
}
