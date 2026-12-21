package watch

import (
	"context"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

var escape = regexp.MustCompile("\x1b\\[[0-9;:]*[A-Za-z]")

// screen is what the model draws, without colors.
func screen(m Model) string { return escape.ReplaceAllString(strings.Join(m.lines(), "\n"), "") }

func press(m Model, keys ...tea.KeyPressMsg) Model {
	for _, key := range keys {
		next, _ := m.Update(key)
		m = next.(Model)
	}
	return m
}

var (
	up    = tea.KeyPressMsg{Code: tea.KeyUp}
	down  = tea.KeyPressMsg{Code: tea.KeyDown}
	enter = tea.KeyPressMsg{Code: tea.KeyEnter}
	esc   = tea.KeyPressMsg{Code: tea.KeyEscape}
)

const gib = 1 << 30

func agents() []Agent {
	return []Agent{
		{Name: "broken", State: Damaged, Reason: "agent.json: malformed"},
		{Name: "grace", Display: "Grace", State: Stopped, Kit: "helper 1.2.0", Created: "2026-12-01", CPUs: 2, MemoryGiB: 4, RootGiB: 20, Services: []string{"model"}},
		{Name: "ada", Display: "Ada", State: Running, AtBoot: true, Kit: "helper 1.2.0", Hermes: "1.0.8", Created: "2026-12-01",
			CPUs: 4, MemoryGiB: 8, RootGiB: 20, DockerGiB: 10, Services: []string{"model", "slack-bot"}, NoKeys: []string{"search"},
			Live: &Live{CPU: 0.42, CPUs: 4, MemoryUsed: 2 * gib, MemoryLimit: 8 * gib, DiskUsed: 12 * gib, DiskSize: 20 * gib, Uptime: 76 * time.Hour}},
	}
}

// host is a machine of 32 CPUs with these counters, 15 of 125 GiB of memory and 350 of 1843
// GiB of disk in use.
func host(busy, total uint64) Machine {
	return Machine{Cores: 32, CPUBusy: busy, CPUTotal: total, MemoryUsed: 15 * gib, MemorySize: 125 * gib, DiskUsed: 350 * gib, DiskSize: 1843 * gib}
}

func model(width, height int, list []Agent) Model {
	m := New(context.Background(), nil, time.Second)
	next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	next, _ = next.Update(snapshotMsg(Snapshot{Host: "host", Agents: list, Machine: host(0, 0),
		At: time.Date(2026, 12, 21, 13, 42, 5, 0, time.UTC)}))
	return next.(Model)
}

// Every line the screen draws is exactly as wide as the terminal, at any size: a line too long
// would wrap and break every pane below it.
func TestEveryLineFitsTheTerminal(t *testing.T) {
	for _, size := range [][2]int{{120, 40}, {80, 24}, {79, 24}, {60, 30}, {40, 10}, {20, 5}, {200, 60}} {
		for _, m := range []Model{model(size[0], size[1], agents()), press(model(size[0], size[1], agents()), enter),
			model(size[0], size[1], nil), press(model(size[0], size[1], agents()), down, down)} {
			lines := m.lines()
			if len(lines) != size[1] {
				t.Errorf("%v: %d lines", size, len(lines))
			}
			for _, line := range lines {
				if w := lipgloss.Width(line); w != size[0] {
					t.Errorf("%v: %d columns: %q", size, w, escape.ReplaceAllString(line, ""))
				}
			}
		}
	}
}

// The wide screen: the running agent first and selected, its live figures beside the list.
func TestTheWideScreen(t *testing.T) {
	got := screen(model(100, 20, agents()))
	for _, want := range []string{" troupe · host", "3 agents, 1 running   13:42:05", "╭ Agents ─",
		"● Ada", "0.42 CPU", "✕ broken", "damaged", "○ Grace", "stopped",
		"╭ Ada ─", "running · 3d 4h ╮", "Kit        helper 1.2.0 (ships Hermes 1.0.8)", "At boot    yes",
		"CPU        0.42 of 4", "Memory     2.0 GiB of 8.0 GiB", "  25%", "Disk       12.0 GiB of 20.0 GiB", "  60%",
		"Docker     10 GiB disk", "Services   model, slack-bot", "No keys    search",
		"↑↓ select   q quit", "host: CPU - · memory 12% of 125 GiB · disk 19% of 1.8 TiB"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Index(got, "● Ada") > strings.Index(got, "✕ broken") {
		t.Errorf("the running agent is not first:\n%s", got)
	}
}

// The selection moves with the keys, stops at both ends, and the detail follows it: a stopped
// agent shows its sizes in place of live figures, a damaged one its reason.
func TestSelection(t *testing.T) {
	m := model(100, 20, agents())
	if m = press(m, up, up); m.selected != "ada" {
		t.Fatalf("selected %s", m.selected)
	}
	m = press(m, down)
	if got := screen(m); m.selected != "broken" || !strings.Contains(got, "troupe cannot read this agent:") || !strings.Contains(got, "agent.json: malformed") {
		t.Fatalf("selected %s\n%s", m.selected, got)
	}
	m = press(m, down, down, down)
	got := screen(m)
	if m.selected != "grace" || !strings.Contains(got, "╭ Grace ─") || !strings.Contains(got, "Memory     4 GiB") ||
		!strings.Contains(got, "Docker     none") || strings.Contains(got, "░") {
		t.Fatalf("selected %s\n%s", m.selected, got)
	}
	// It stays on its agent when the agents change around it, and moves to the first when it
	// is gone.
	next, _ := m.Update(snapshotMsg(Snapshot{Agents: append([]Agent{{Name: "aaron", State: Stopped}}, agents()...)}))
	if m = next.(Model); m.selected != "grace" {
		t.Fatalf("selected %s", m.selected)
	}
	next, _ = m.Update(snapshotMsg(Snapshot{Agents: agents()[:1]}))
	if m = next.(Model); m.selected != "broken" {
		t.Fatalf("selected %s", m.selected)
	}
}

// A terminal too narrow for both panes shows the list; Enter opens the selected agent alone
// and Esc returns. Widening it shows both again.
func TestTheNarrowScreen(t *testing.T) {
	m := model(60, 20, agents())
	if got := screen(m); !strings.Contains(got, "╭ Agents ─") || strings.Contains(got, "Kit ") || !strings.Contains(got, "enter open") {
		t.Fatalf("list:\n%s", got)
	}
	m = press(m, enter)
	if got := screen(m); strings.Contains(got, "╭ Agents ─") || !strings.Contains(got, "CPU        0.42 of 4") || !strings.Contains(got, "esc back") {
		t.Fatalf("opened:\n%s", got)
	}
	if got := screen(press(m, esc)); !strings.Contains(got, "╭ Agents ─") {
		t.Fatalf("back:\n%s", got)
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	if got := screen(next.(Model)); !strings.Contains(got, "╭ Agents ─") || !strings.Contains(got, "CPU        0.42 of 4") {
		t.Fatalf("widened:\n%s", got)
	}
}

// Each read adds the running agents' CPU to their history, the newest on the right, kept to
// historyLen; an agent that stops loses its history.
func TestHistory(t *testing.T) {
	m := model(100, 20, nil)
	for i := 0; i < historyLen+10; i++ {
		list := agents()
		list[2].Live.CPU = 4 * float64(i%2) // idle, then all four CPUs
		next, _ := m.Update(snapshotMsg(Snapshot{Agents: list}))
		m = next.(Model)
	}
	if h := m.history["ada"]; len(h) != historyLen || h[len(h)-1] != 1 || h[len(h)-2] != 0 {
		t.Fatalf("history %d, ends %v", len(m.history["ada"]), m.history["ada"][historyLen-2:])
	}
	if got := screen(m); !strings.Contains(got, "▁█▁█ ") {
		t.Fatalf("no history drawn:\n%s", got)
	}
	list := agents()
	list[2].Live, list[2].State = nil, Stopped
	next, _ := m.Update(snapshotMsg(Snapshot{Agents: list}))
	if len(next.(Model).history) != 0 {
		t.Fatalf("history kept: %v", next.(Model).history)
	}
}

// A figure msb did not report is "-" with no bar, never zero; one past its size is drawn full,
// not past the pane. A bar is green, amber from three quarters and red from nine tenths.
func TestMeters(t *testing.T) {
	list := agents()
	list[2].Live.MemoryLimit, list[2].Live.DiskUsed = 0, 30*gib
	got := screen(model(100, 20, list))
	if !strings.Contains(got, "Memory     -") || !strings.Contains(got, "Disk       20.0 GiB of 20.0 GiB") || !strings.Contains(got, " 100%") {
		t.Fatalf("%s", got)
	}
	for share, want := range map[uint64]lipgloss.Style{10: green, 74: green, 75: amber, 89: amber, 90: red, 100: red} {
		if bar := meter("Disk", share, 100, 30)[1]; !strings.Contains(bar, want.Render(strings.Repeat("█", int(float64(share)/100*24+0.5)))) {
			t.Errorf("%d%%: %q", share, bar)
		}
	}
}

// Text from a record or an error is drawn as it is, so a control character in it never reaches
// the terminal: an escape sequence there would be the terminal's to obey.
func TestControlCharactersAreNeverDrawn(t *testing.T) {
	evil := "a\x1b[2J\x1b]0;x\x07b\r\nc\x00\u202e"
	list := []Agent{{Name: evil, Display: evil, State: Damaged, Reason: evil},
		{Name: "ada", Display: evil, State: Running, Kit: evil, Hermes: evil, Created: evil, Services: []string{evil}, NoKeys: []string{evil}},
		{Name: "bob", Display: "Bob", State: evil}}
	m := model(100, 20, list)
	next, _ := m.Update(snapshotMsg(Snapshot{Host: evil, Agents: list}))
	m = next.(Model)
	if got := m.snap; got.Host != "a[2J]0;xbc" || got.Agents[2].State != "a[2J]0;xbc" {
		t.Fatalf("%q %q", got.Host, got.Agents[2].State)
	}
	for _, view := range []Model{m, press(m, down), press(m, down, down)} {
		raw := strings.Join(view.lines(), "\n")
		if rest := escape.ReplaceAllString(raw, ""); strings.ContainsAny(rest, "\x1b\x07\r\x00\u202e") || !strings.Contains(rest, "a[2J]0;xbc") {
			t.Fatalf("%q", rest)
		}
	}
}

// q and Ctrl+C end the screen; a tick reads again unless a read is still under way.
func TestQuitAndTheClock(t *testing.T) {
	m := model(100, 20, agents())
	for _, key := range []tea.KeyPressMsg{{Code: 'q', Text: "q"}, {Code: 'c', Mod: tea.ModCtrl}} {
		_, cmd := m.Update(key)
		if cmd == nil {
			t.Fatalf("%s does not quit", key.String())
		}
		if _, quit := cmd().(tea.QuitMsg); !quit {
			t.Fatalf("%s: %T", key.String(), cmd())
		}
	}
	// A tick's command is the next tick alone while a read is under way, and a read with it
	// otherwise. The first read is Init's, so a new screen is reading from the start.
	reads := func(m Model) bool {
		m.interval = time.Millisecond
		_, cmd := m.Update(tickMsg{})
		_, batch := cmd().(tea.BatchMsg)
		return batch
	}
	if fresh := New(context.Background(), nil, time.Second); !fresh.reading || reads(fresh) {
		t.Fatal("a tick before the first snapshot starts a second read")
	}
	if !reads(m) {
		t.Fatal("a tick did not start a read")
	}
	next, _ := m.Update(tickMsg{})
	if m = next.(Model); !m.reading || reads(m) {
		t.Fatal("a tick during a read starts another")
	}
	next, _ = m.Update(snapshotMsg(Snapshot{Agents: agents()}))
	if next.(Model).reading {
		t.Fatal("a snapshot did not end the read")
	}
}

// Before the first read and on a machine without agents the screen says so.
func TestEmptyScreens(t *testing.T) {
	m := New(context.Background(), nil, time.Second)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	if got := screen(next.(Model)); !strings.Contains(got, "Reading the agents") {
		t.Fatalf("%s", got)
	}
	if got := screen(model(100, 20, nil)); !strings.Contains(got, "No agents yet. Create one with: troupe create") || !strings.Contains(got, "0 agents, 0 running") {
		t.Fatalf("%s", got)
	}
	if got := screen(model(10, 3, agents())); !strings.Contains(got, "troupe wa") {
		t.Fatalf("%q", got)
	}
}

// One read without figures for an agent that runs (msb's metrics failed once) keeps it counted
// as running, in its place, with its history; a figure that is not a number draws as nothing.
func TestAReadWithoutFiguresKeepsWhatWasKnown(t *testing.T) {
	m := model(100, 20, agents())
	next, _ := m.Update(snapshotMsg(Snapshot{Agents: agents()}))
	list := agents()
	list[2].Live = nil
	next, _ = next.Update(snapshotMsg(Snapshot{Agents: list}))
	m = next.(Model)
	if got := screen(m); len(m.history["ada"]) != 2 || m.snap.Agents[0].Name != "ada" || !strings.Contains(got, "3 agents, 1 running") {
		t.Fatalf("history %v, first %s\n%s", m.history["ada"], m.snap.Agents[0].Name, got)
	}
	list = agents()
	list[2].Live.CPU = math.NaN()
	next, _ = m.Update(snapshotMsg(Snapshot{Agents: list}))
	if h := next.(Model).history["ada"]; h[len(h)-1] != 0 || !strings.Contains(spark([]float64{math.NaN(), 2, -1}, 4), " ▁█▁") {
		t.Fatalf("%v %q", h, spark([]float64{math.NaN(), 2, -1}, 4))
	}
	screen(next.(Model))
}

// A list of services longer than the pane continues on the next lines, whole.
func TestLongFieldsWrap(t *testing.T) {
	list := agents()
	list[2].Services = []string{"model", "slack-bot", "github", "search", "whatsapp", "calendar", "mail", "drive", "maps", "weather"}
	got := screen(model(80, 24, list))
	for _, service := range list[2].Services {
		if !strings.Contains(got, service) {
			t.Errorf("missing %s in\n%s", service, got)
		}
	}
}

// The last line shows how much of the machine is in use. Its CPU figure is how far the kernel's
// counters moved between two reads: unknown on the first, and after counters that stood still
// or went backwards. The sizes go when the terminal has no room for them, then the whole part.
func TestTheMachine(t *testing.T) {
	last := func(m Model) string { lines := strings.Split(screen(m), "\n"); return lines[len(lines)-1] }
	read := func(m Model, c Machine) Model {
		next, _ := m.Update(snapshotMsg(Snapshot{Agents: agents(), Machine: c}))
		return next.(Model)
	}
	m := read(New(context.Background(), nil, time.Second), host(1000, 4000))
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	m = next.(Model)
	if got := last(m); !strings.Contains(got, "host: CPU - · memory 12% of 125 GiB") {
		t.Fatalf("first read: %s", got)
	}
	m = read(m, host(1025, 4100))
	if got := last(m); !strings.Contains(got, "host: CPU 25% of 32 · memory 12% of 125 GiB · disk 19% of 1.8 TiB ") {
		t.Fatalf("second read: %s", got)
	}
	for name, c := range map[string]Machine{"stood still": host(1025, 4100), "backwards": host(10, 50), "busy backwards": host(1000, 4200), "unread": host(0, 0)} {
		if got := last(read(m, c)); !strings.Contains(got, "host: CPU - · memory") {
			t.Errorf("%s: %s", name, got)
		}
	}
	// A read that failed is not the start of an interval either.
	if got := last(read(read(m, host(0, 0)), host(2000, 5000))); !strings.Contains(got, "CPU - ·") {
		t.Errorf("after an unread: %s", got)
	}
	// The form is chosen with every figure at its widest, so it holds from one read to the
	// next: with sizes from 90 columns here, without from 80 (under 80 the keys are longer and
	// it needs 75), and none below.
	for width, want := range map[int]string{90: "· disk 19% of 1.8 TiB ", 89: "host: CPU 25% · memory 12% · disk 19% ", 80: "host: CPU 25% · memory 12% · disk 19% ",
		75: "host: CPU 25% · memory 12% · disk 19% ", 74: " q quit" + strings.Repeat(" ", 42)} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 20})
		if got := last(next.(Model)); !strings.HasSuffix(got, want) {
			t.Errorf("%d columns: %q", width, got)
		}
		first := read(New(context.Background(), nil, time.Second), host(1, 2))
		next, _ = first.Update(tea.WindowSizeMsg{Width: width, Height: 20})
		if got := last(next.(Model)); strings.Contains(got, "GiB") != strings.Contains(want, "TiB") || strings.Contains(got, "host:") != strings.Contains(want, "disk") {
			t.Errorf("%d columns, CPU unknown: another form: %q", width, got)
		}
	}
	// A figure that could not be read is left out, and each one has the color of its level.
	if got := last(read(m, Machine{CPUBusy: 1123, CPUTotal: 4200, DiskUsed: 9, DiskSize: 10})); !strings.Contains(got, "host: CPU 98% · disk 90% of 0 MiB ") {
		t.Errorf("partial: %s", got)
	}
	for share, want := range map[float64]lipgloss.Style{0.744: green, 0.746: amber, 0.75: amber, 0.894: amber, 0.896: red, 0.9: red} {
		if level(share).Render("x") != want.Render("x") {
			t.Errorf("level %v", share)
		}
	}
	raw := read(m, Machine{MemoryUsed: 95, MemorySize: 100, DiskUsed: 896, DiskSize: 1000}).machine(true, false)
	if !strings.Contains(raw, red.Render("95%")) || !strings.Contains(raw, red.Render("90%")) {
		t.Errorf("memory at 95%%, disk at 89.6%%: %q", raw)
	}
	// More in use than there is, or counters where busy outran the total, read as all of it.
	if got := last(read(m, Machine{CPUBusy: 3000, CPUTotal: 4200, MemoryUsed: 9, MemorySize: 3, DiskUsed: 9, DiskSize: 3})); !strings.Contains(got, "CPU 100% · memory 100% of 0 MiB · disk 100% of 0 MiB") {
		t.Errorf("over: %s", got)
	}
	if got := last(read(m, Machine{MemoryUsed: 1, MemorySize: 2})); strings.Contains(got, "disk") || !strings.Contains(got, "memory 50%") {
		t.Errorf("no disk: %s", got)
	}
	if bytes(1843*gib) != "1.8 TiB" || bytes(1023*gib) != "1023 GiB" {
		t.Errorf("%s %s", bytes(1843*gib), bytes(1023*gib))
	}
}
