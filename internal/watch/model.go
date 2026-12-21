package watch

import (
	"context"
	"sort"
	"time"

	tea "charm.land/bubbletea/v2"
)

// historyLen is how many samples of an agent's CPU the screen keeps: the width of the widest
// history it draws.
const historyLen = 120

// narrow is the width under which the list and the detail no longer fit side by side.
const narrow = 80

// Model is the screen's state. It is a value: Update returns the next one.
type Model struct {
	ctx      context.Context
	source   Source
	interval time.Duration

	snap     Snapshot
	loaded   bool
	reading  bool
	selected string // an agent's name: the selection follows the agent, not its row
	history  map[string][]float64
	width    int
	height   int
	// cpu is the share of the machine's CPUs in use between the last two reads, negative while
	// unknown; busy and total are the last read's counters, counted says there was one.
	cpu         float64
	busy, total uint64
	counted     bool
	// opened is the selected agent shown alone, on a terminal too narrow for both panes.
	opened bool
}

type snapshotMsg Snapshot
type tickMsg struct{}

// New is the screen over source, read again every interval.
func New(ctx context.Context, source Source, interval time.Duration) Model {
	// reading from the start: Init reads, and a tick that comes before that read ends must not
	// start a second one.
	return Model{ctx: ctx, source: source, interval: interval, history: map[string][]float64{}, reading: true, cpu: -1}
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
		if m.width >= narrow {
			m.opened = false
		}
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
			m = m.move(-1)
		case "down", "j":
			m = m.move(1)
		case "enter":
			m.opened = m.width < narrow && m.index() >= 0
		case "esc", "backspace", "left", "h":
			m.opened = false
		}
	}
	return m, nil
}

// took is the model with a new snapshot: each running agent's CPU joins its history, an agent
// that is gone loses its own, and the selection stays on its agent (the first one when it left).
func (m Model) took(s Snapshot) Model {
	// The agents that run come first, each group in the order it was read (by name).
	sort.SliceStable(s.Agents, func(i, j int) bool { return s.Agents[i].up() && !s.Agents[j].up() })
	m.snap, m.loaded, m.reading = s, true, false
	// Counters that stood still or went backwards (a read that failed, a counter that
	// wrapped) say nothing about this interval.
	m.cpu = -1
	if c := s.Machine; m.counted && c.CPUTotal > m.total && c.CPUBusy >= m.busy {
		m.cpu = min(float64(c.CPUBusy-m.busy)/float64(c.CPUTotal-m.total), 1)
	}
	m.busy, m.total, m.counted = s.Machine.CPUBusy, s.Machine.CPUTotal, s.Machine.CPUTotal > 0
	history := map[string][]float64{}
	for _, a := range s.Agents {
		switch {
		case a.Live != nil:
			share := 0.0
			if a.Live.CPUs > 0 && a.Live.CPU >= 0 { // false for a NaN too
				share = min(a.Live.CPU/float64(a.Live.CPUs), 1)
			}
			h := append(append([]float64{}, m.history[a.Name]...), share)
			if len(h) > historyLen {
				h = h[len(h)-historyLen:]
			}
			history[a.Name] = h
		case a.up() && len(m.history[a.Name]) > 0:
			// It runs, and this read has no figures for it (msb's metrics failed once): its
			// history waits for the next read. A stopped agent starts a new one.
			history[a.Name] = m.history[a.Name]
		}
	}
	m.history = history
	if m.index() < 0 {
		m.selected, m.opened = "", false
		if len(s.Agents) > 0 {
			m.selected = s.Agents[0].Name
		}
	}
	return m
}

// index is the selected agent's row, -1 when there is none.
func (m Model) index() int {
	for i, a := range m.snap.Agents {
		if a.Name == m.selected {
			return i
		}
	}
	return -1
}

func (m Model) move(by int) Model {
	if len(m.snap.Agents) == 0 {
		return m
	}
	i := min(max(m.index()+by, 0), len(m.snap.Agents)-1)
	m.selected = m.snap.Agents[i].Name
	return m
}

// up reports that the agent's VM runs: msb measures it, or its state says so while this read
// has no figures for it.
func (a Agent) up() bool {
	return a.Live != nil || a.State == Running || a.State == Outside
}
