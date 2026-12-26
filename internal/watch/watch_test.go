package watch

import (
	"context"
	"fmt"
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
	up   = tea.KeyPressMsg{Code: tea.KeyUp}
	down = tea.KeyPressMsg{Code: tea.KeyDown}
)

const gib = 1 << 30

func live(cpu float64) *Live {
	return &Live{CPU: cpu, CPUs: 4, MemoryUsed: 2 * gib, MemoryLimit: 8 * gib, DiskUsed: 44 * gib, DiskSize: 200 * gib,
		Docker: true, DockerUsed: 41 * gib, DockerSize: 50 * gib, Uptime: 76 * time.Hour}
}

// release is what a release build shows, dev what the dev build adds to it.
func release() Snapshot {
	return Snapshot{Host: "host", At: time.Date(2026, 12, 21, 13, 42, 5, 0, time.UTC), Machine: host(0, 0), Agents: []Agent{
		{Name: "Ada", State: Running, Type: "helper", Version: "1.2.0", Newer: true, Live: live(0.42)},
		{Name: "broken", State: Damaged, Reason: "agent.json: malformed"},
		{Name: "Grace", State: Stopped, Type: "helper", Version: "1.3.0"},
	}}
}

func dev() Snapshot {
	s := release()
	bare := live(4)
	bare.Docker, bare.Uptime = false, 12*time.Minute
	s.Labs = []Agent{{Name: "helper", State: Running, Type: "helper", Version: "1.3.0", Live: live(1)}, {Name: "helper 2", State: Running, Type: "helper", Version: "1.3.0", Live: bare}}
	s.Kits = []Kit{{Name: "helper", Version: "1.3.0", Hermes: "1.0.8", Newer: true}, {Name: "sentry", Version: "2.0.0", Hermes: "1.1.1"}, {Name: "unread"}}
	s.LatestHermes = "1.1.1"
	s.Notices = []string{"microsandbox 0.8.5 → 0.8.7"}
	s.Machine.CPUTemp, s.Machine.NVMeTemp = Temp{C: 34}, Temp{C: 35, Warn: 75}
	return s
}

// host is a machine with these counters, 15 of 125 GiB of memory and 350 of 1843 GiB of disk
// in use.
func host(busy, total uint64) Machine {
	return Machine{CPUBusy: busy, CPUTotal: total, MemoryUsed: 15 * gib, MemorySize: 125 * gib, DiskUsed: 350 * gib, DiskSize: 1843 * gib}
}

func model(width, height int, s Snapshot) Model {
	next, _ := New(context.Background(), nil, time.Second).Update(tea.WindowSizeMsg{Width: width, Height: height})
	return took(next.(Model), s)
}

func took(m Model, s Snapshot) Model {
	next, _ := m.Update(snapshotMsg(s))
	return next.(Model)
}

// Every line the screen draws is exactly as wide as the terminal, and there are as many as it
// has, at any size: one too many or too long would scroll or wrap the whole screen.
func TestEveryLineFitsTheTerminal(t *testing.T) {
	for _, width := range []int{20, 45, 60, 73, 80, 100, 120, 200} {
		for _, height := range []int{5, 8, 12, 16, 24, 40} {
			for name, m := range map[string]Model{"release": model(width, height, release()), "dev": model(width, height, dev()),
				"empty": model(width, height, Snapshot{}), "scrolled": press(model(width, height, dev()), down, down)} {
				lines := m.lines()
				if len(lines) != height {
					t.Errorf("%s %dx%d: %d lines", name, width, height, len(lines))
				}
				for _, line := range lines {
					if w := lipgloss.Width(line); w != width {
						t.Errorf("%s %dx%d: %d columns: %q", name, width, height, w, escape.ReplaceAllString(line, ""))
					}
				}
			}
		}
	}
}

// The dev build's screen: agents, Labs right below them, then at the bottom the kits, the
// problems and the host.
func TestTheWholeScreen(t *testing.T) {
	got := screen(model(110, 26, dev()))
	var lines []string
	for _, line := range strings.Split(got, "\n") {
		lines = append(lines, strings.TrimRight(line, " "))
	}
	want := []string{
		"AGENTS          KIT        VERSION     STATE      CPU  MEMORY         DISK           DOCKER",
		" Ada             helper     1.2.0 ↑     up 3d      10%  █░░░   2.0/8G  █░░░  44/200G  ███░ ~41.0/50G",
		" broken                                 damaged",
		" Grace           helper     1.3.0       stopped",
		"",
		" LABS",
		" helper          helper     1.3.0       up 3d      25%",
		" helper 2        helper     1.3.0       up 12m    100%",
	}
	for i, w := range want {
		if !strings.HasPrefix(strings.TrimPrefix(lines[i+1], " "), strings.TrimPrefix(w, " ")) {
			t.Errorf("line %d\n got %q\nwant %q", i+1, lines[i+1], w)
		}
	}
	for i, w := range []string{
		" KITS            VERSION    HERMES      latest Hermes 1.1.1",
		" helper          1.3.0      1.0.8 ↑",
		" sentry          2.0.0      1.1.1",
		" unread          unknown    unknown",
		"",
		" broken: troupe cannot read this agent: agent.json: malformed",
		" microsandbox 0.8.5 → 0.8.7",
		"",
	} {
		if at := len(lines) - 9 + i; lines[at] != w {
			t.Errorf("line %d\n got %q\nwant %q", at, lines[at], w)
		}
	}
	if last := lines[len(lines)-1]; !strings.HasPrefix(last, " q quit ") || !strings.HasSuffix(last, "host: CPU    -  34°C · memory  12% of 125 GiB · disk  19% of 1.8 TiB · NVMe  35°C") {
		t.Errorf("%q", last)
	}
	if t.Failed() {
		t.Log("\n" + got)
	}
	// The release build has neither part, whatever else it shows.
	if got := screen(model(110, 26, release())); strings.Contains(got, "LABS") || strings.Contains(got, "KITS") || strings.Contains(got, "°C") || !strings.Contains(got, "Grace") {
		t.Errorf("release:\n%s", got)
	}
}

// Nothing moves as figures change. The same VMs, with every figure at its smallest, its largest,
// unknown, or stopped, keep each name on its line and each column at its place; and a Lab that
// comes or goes moves no agent and no kit.
func TestNothingMoves(t *testing.T) {
	small, large := dev(), dev()
	for _, rows := range [][]Agent{small.Agents, small.Labs} {
		for i := range rows {
			rows[i].Newer = false
			if rows[i].Live != nil {
				rows[i].Live = &Live{CPUs: 4, MemoryLimit: 12 * gib, DiskSize: 200 * gib, Docker: true, DockerSize: 50 * gib, Uptime: time.Second}
			}
		}
	}
	small.Kits[0].Newer, small.Notices = false, nil
	small.Machine = Machine{CPUTotal: 100, MemorySize: 125 * gib, DiskSize: 1843 * gib, CPUTemp: Temp{C: 5}, NVMeTemp: Temp{C: 5}}
	for _, rows := range [][]Agent{large.Agents, large.Labs} {
		for i := range rows {
			if rows[i].Live != nil {
				rows[i].Live = &Live{CPU: 8, CPUs: 4, MemoryUsed: 12 * gib, MemoryLimit: 12 * gib, DiskUsed: 200 * gib, DiskSize: 200 * gib,
					Docker: true, DockerUsed: 50 * gib, DockerSize: 50 * gib, Uptime: 999 * 24 * time.Hour}
			}
		}
	}
	large.Notices = []string{"a", "b", "c", "d", "e"}
	large.Machine = Machine{CPUBusy: 100, CPUTotal: 100, MemoryUsed: 125 * gib, MemorySize: 125 * gib, DiskUsed: 1843 * gib, DiskSize: 1843 * gib,
		CPUTemp: Temp{C: 105}, NVMeTemp: Temp{C: 100, Warn: 75}}
	unknown, stopped := dev(), dev()
	unknown.Machine.CPUTemp, unknown.Machine.NVMeTemp = Temp{}, Temp{}
	unknown.LatestHermes = ""
	unknown.Machine.MemorySize, unknown.Machine.DiskSize = 0, 0
	for _, rows := range [][]Agent{unknown.Agents, unknown.Labs} {
		for i := range rows {
			if rows[i].Live != nil {
				rows[i].Live = &Live{CPU: math.NaN(), Docker: true}
			}
		}
	}
	unread := dev()
	unread.Agents[0].Live = nil
	stopped.Agents[0].Live, stopped.Agents[0].State = nil, Stopped
	fewer, more := dev(), dev()
	fewer.Labs = []Agent{}
	more.Labs = append(more.Labs, Agent{Name: "sentry", State: Running, Type: "sentry", Version: "2.0.0", Live: live(1)})

	// place is where each text first starts, by line and column.
	place := func(m Model, texts ...string) string {
		var at []string
		lines := strings.Split(screen(m), "\n")
		for _, text := range texts {
			found := "absent"
			for i, line := range lines {
				if before, _, ok := strings.Cut(line, text); ok {
					found = fmt.Sprintf("%d:%d", i, lipgloss.Width(before))
					break
				}
			}
			at = append(at, text+" "+found)
		}
		return strings.Join(at, ", ")
	}
	columns := func(m Model) string {
		// The names of the columns are there once, and each row's cells start under them.
		return place(m, "AGENTS", "KIT ", "VERSION", "STATE", "CPU", "DISK", "Ada", "Grace", "KITS", "HERMES", " sentry", "q quit")
	}
	for _, width := range []int{45, 60, 80, 100, 130} {
		base := model(width, 30, dev())
		want := columns(base)
		for name, s := range map[string]Snapshot{"small": small, "large": large, "unknown": unknown, "unread": unread, "stopped": stopped, "no Lab": fewer} {
			next := took(base, s)
			if got := columns(next); got != want {
				t.Errorf("%d columns, %s:\n got %s\nwant %s\n%s", width, name, got, want, screen(next))
			}
			// Every row's cells start at their columns: what is between two columns is empty.
			l := next.layout()
			for _, a := range append(append([]Agent{}, next.snap.Agents...), next.snap.Labs...) {
				row, at := []rune(escape.ReplaceAllString(l.row(a), "")), 1
				for i, w := range l.widths() {
					if w == 0 {
						continue
					}
					if i > 0 {
						if between := string(row[min(at, len(row)):min(at+l.gap, len(row))]); strings.TrimSpace(between) != "" {
							t.Errorf("%d columns, %s: %q before column %d of %q", width, name, between, i, string(row))
						}
						at += l.gap
					}
					at += w
				}
			}
			if name != "no Lab" && place(next, "LABS", "helper 2") != place(base, "LABS", "helper 2") {
				t.Errorf("%d columns, %s: the Labs moved", width, name)
			}
			// The host's figures stay where they are too: their names, found on the last line.
			last := func(m Model) string {
				lines := strings.Split(screen(m), "\n")
				line, at := lines[len(lines)-1], ""
				for _, name := range []string{"CPU", "mem", "disk", "NVMe"} {
					before, _, _ := strings.Cut(line, name)
					at += fmt.Sprint(lipgloss.Width(before), " ")
				}
				return at
			}
			if last(next) != last(base) {
				t.Errorf("%d columns, %s: the host's figures moved\n%s\n%s", width, name, screen(base), screen(next))
			}
		}
		if got := place(took(base, more), "Ada", "Grace", "LABS", "helper 2", "KITS", " unread"); got != place(base, "Ada", "Grace", "LABS", "helper 2", "KITS", " unread") {
			t.Errorf("%d columns: one more Lab moved something: %s", width, got)
		}
	}
	// The widest figures there are fit the columns: none is cut, so all end with their unit.
	if got := screen(model(110, 30, large)); strings.Count(got, "200.0/200G")+strings.Count(got, " 200/200G") != 3 || strings.Count(got, "~50.0/50G") != 3 || strings.Count(got, "up 999d") != 3 {
		t.Errorf("a figure was cut:\n%s", got)
	}
}

// What the terminal has no room for goes in this order: the bars, the sizes, the state, the kit.
// At every width the figures that warn stay.
func TestTheNarrowForms(t *testing.T) {
	for _, c := range []struct {
		width        int
		has, has_not []string
	}{
		{110, []string{"█░░░", "44/200G", "KIT", "STATE"}, nil},
		{95, []string{"44/200G", "~41.0/50G", "KIT", "STATE"}, []string{"█", "░"}},
		{80, []string{" 22%", "~82%", "KIT", "STATE"}, []string{"200G", "█"}},
		{61, []string{" 22%", "~82%", "KIT "}, []string{"STATE", "up 3d"}},
		{50, []string{" 22%", "~82%", "VERSION"}, []string{"STATE", "KIT "}},
		{45, []string{" 22%", "~82%", "VERSION"}, []string{"STATE", "KIT "}},
		{60, []string{"latest Hermes 1.1.1"}, nil},
		{52, []string{"latest 1.1.1"}, []string{"latest Hermes"}},
		{40, []string{"HERMES", "1.0.8 ↑"}, []string{"latest"}}, // whole or not at all
	} {
		got := screen(model(c.width, 30, dev()))
		for _, text := range c.has {
			if !strings.Contains(got, text) {
				t.Errorf("%d columns: no %q in\n%s", c.width, text, got)
			}
		}
		for _, text := range c.has_not {
			if strings.Contains(got, text) {
				t.Errorf("%d columns: %q in\n%s", c.width, text, got)
			}
		}
	}
}

// The arrows scroll the agents and Labs, only when they do not fit and never past the end; the
// kits stay.
func TestScrolling(t *testing.T) {
	s := dev()
	for i := range 20 {
		s.Labs = append(s.Labs, Agent{Name: fmt.Sprintf("vm%02d", i), State: Stopped})
	}
	m := model(100, 24, s)
	if got := screen(m); !strings.Contains(got, "↑↓ scroll") || !strings.Contains(got, "Ada") || strings.Contains(got, "vm19") {
		t.Fatalf("top:\n%s", got)
	}
	for range 50 {
		m = press(m, down)
	}
	got := screen(m)
	if !strings.Contains(got, "vm19") || strings.Contains(got, "Ada") || !strings.Contains(got, "AGENTS") || !strings.Contains(got, "KITS") {
		t.Fatalf("end:\n%s", got)
	}
	if again := screen(press(m, down)); again != got {
		t.Fatalf("past the end:\n%s", again)
	}
	if back := screen(press(m, up)); back == got {
		t.Fatal("up does not scroll back at once")
	}
	// The Labs go: the agents are in view again without a key.
	if got := screen(took(m, dev())); !strings.Contains(got, "Ada") || strings.Contains(got, "scroll") {
		t.Fatalf("after the Labs went:\n%s", got)
	}
	if fits := model(100, 40, dev()); screen(press(fits, down, down)) != screen(fits) {
		t.Fatal("scrolled though everything fits")
	}
}

// Problems come worst first, and more than there is room for are counted, never dropped in
// silence.
func TestProblems(t *testing.T) {
	if got := screen(model(100, 30, Snapshot{Agents: []Agent{{Name: "Hal", State: "no VM"}}})); !strings.Contains(got, " Hal: has no VM") {
		t.Errorf("no VM:\n%s", got)
	}
	s := dev()
	s.Agents = append(s.Agents, Agent{Name: "Hal", State: Outside}, Agent{Name: "Ivy", State: Failed})
	m := model(100, 30, s)
	lines := strings.Split(screen(m), "\n")
	got := []string{strings.TrimSpace(lines[26]), strings.TrimSpace(lines[27]), strings.TrimSpace(lines[28])}
	if want := "broken: troupe cannot read this agent: agent.json: malformed|Ivy: its unit failed|and 2 more"; strings.Join(got, "|") != want {
		t.Fatalf("got %q\n%s", got, screen(m))
	}
	if got := screen(model(100, 9, s)); !strings.Contains(got, "4 problems") {
		t.Fatalf("one line:\n%s", got)
	}
}

// An unknown figure reads "-", never nothing in use, and each figure has the color of its level.
func TestFigures(t *testing.T) {
	l := model(110, 20, dev()).layout()
	if got := escape.ReplaceAllString(l.figure(0, 0, "~"), ""); strings.TrimSpace(got) != "-" || lipgloss.Width(got) != l.docker {
		t.Errorf("unknown: %q", got)
	}
	for _, c := range []struct {
		used, size uint64
		want       string
	}{{62 * gib / 10, 12 * gib, "6.2/12G"}, {99 * gib, 99 * gib, "99.0/99G"}, {44 * gib, 200 * gib, "44/200G"}, {999 * gib, 999 * gib, "999/999G"},
		{1536 * gib, 1843 * gib, "1.5/1.8T"}, {gib / 4, gib / 2, "0.2/0.5G"}, {996 * gib / 10, 996 * gib / 10, "100/100G"}, {996 * gib / 100, 996 * gib / 100, "10.0/10G"},
		{12 * 1024 * gib, 12 * 1024 * gib, "12/12T"}, {10230 * gib, 10230 * gib, "10/10T"}} {
		if got := of(c.used, c.size); got != c.want || len(got) > sizeWidth {
			t.Errorf("%d of %d: %s, want %s", c.used, c.size, got, c.want)
		}
	}
	if raw := l.figure(9, 3, ""); !strings.Contains(raw, red.Render("████")) {
		t.Errorf("more than its size: %q", raw)
	}
	// An estimate is never red: the file of a disk that was full once stays that size.
	if raw := l.figure(50*gib, 50*gib, "~"); !strings.Contains(raw, amber.Render("████")) {
		t.Errorf("a full estimate: %q", raw)
	}
	for share, want := range map[float64]lipgloss.Style{0.744: green, 0.746: amber, 0.75: amber, 0.894: amber, 0.896: red, 0.9: red} {
		if level(share).Render("x") != want.Render("x") {
			t.Errorf("level %v", share)
		}
	}
	// A drive at the limit it declares is amber; a sensor without one never is.
	if degrees(Temp{C: 75, Warn: 75}) != amber.Render(" 75°C") || degrees(Temp{C: 99}) != " 99°C" {
		t.Errorf("%q %q", degrees(Temp{C: 75, Warn: 75}), degrees(Temp{C: 99}))
	}
}

// Text from a record, an image or a registry is drawn as it is, so a control character in it
// never reaches the terminal: an escape sequence there would be the terminal's to obey.
func TestControlCharactersAreNeverDrawn(t *testing.T) {
	evil := "a\x1b[2J\x1b]0;x\x07b\r\nc\x00\u202e"
	rows := []Agent{{Name: evil, State: Damaged, Reason: evil}, {Name: "ada", State: evil, Type: evil, Version: evil}}
	m := model(200, 40, Snapshot{Host: evil, Agents: rows, Labs: rows, LatestHermes: evil, Unlisted: evil, Notices: []string{evil},
		Kits: []Kit{{Name: evil, Version: evil, Hermes: evil}}})
	raw := strings.Join(m.lines(), "\n")
	rest := escape.ReplaceAllString(raw, "")
	if strings.ContainsAny(rest, "\x1b\x07\r\x00\u202e") || strings.Count(rest, "a[2J]0;xbc") < 12 {
		t.Fatalf("%q", rest)
	}
}

// q and Ctrl+C end the screen; a tick reads again unless a read is still under way.
func TestQuitAndTheClock(t *testing.T) {
	m := model(100, 20, release())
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
	if took(m, release()).reading {
		t.Fatal("a snapshot did not end the read")
	}
}

// Before the first read, on a machine without agents and without Labs, the screen says so.
func TestEmptyScreens(t *testing.T) {
	next, _ := New(context.Background(), nil, time.Second).Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	if got := screen(next.(Model)); !strings.Contains(got, "Reading the agents") {
		t.Fatalf("%s", got)
	}
	if got := screen(model(100, 20, Snapshot{Labs: []Agent{}})); !strings.Contains(got, "No agents yet. Create one with: troupe create") ||
		!strings.Contains(got, "0 agents, 0 running") || !strings.Contains(got, " none ") {
		t.Fatalf("%s", got)
	}
	if got := screen(model(100, 20, Snapshot{Unlisted: "permission denied"})); !strings.Contains(got, " The agents cannot be listed: permission denied") || strings.Contains(got, "No agents yet") {
		t.Fatalf("%s", got)
	}
	if unread := New(context.Background(), nil, time.Second); unread.overflow() != 0 {
		t.Fatal("scrolls before the first read")
	}
	if got := screen(model(10, 3, release())); !strings.Contains(got, "troupe wa") {
		t.Fatalf("%q", got)
	}
}

// The machine's CPU figure is how far the kernel's counters moved between two reads: unknown on
// the first, and after counters that stood still or went backwards.
func TestTheMachine(t *testing.T) {
	last := func(m Model) string { lines := strings.Split(screen(m), "\n"); return lines[len(lines)-1] }
	read := func(m Model, c Machine) Model { return took(m, Snapshot{Machine: c}) }
	m := read(model(100, 20, Snapshot{}), host(1000, 4000))
	if got := last(m); !strings.Contains(got, "host: CPU    - · memory  12% of 125 GiB") {
		t.Fatalf("first read: %s", got)
	}
	m = read(m, host(1025, 4100))
	if got := last(m); !strings.Contains(got, "host: CPU  25% · memory  12% of 125 GiB · disk  19% of 1.8 TiB ") {
		t.Fatalf("second read: %s", got)
	}
	for name, c := range map[string]Machine{"stood still": host(1025, 4100), "backwards": host(10, 50), "busy backwards": host(1000, 4200), "unread": host(0, 0)} {
		if got := last(read(m, c)); !strings.Contains(got, "CPU    - ·") {
			t.Errorf("%s: %s", name, got)
		}
	}
	// A read that failed is not the start of an interval either.
	if got := last(read(read(m, host(0, 0)), host(2000, 5000))); !strings.Contains(got, "CPU    - ·") {
		t.Errorf("after an unread: %s", got)
	}
	// More in use than there is reads as all of it.
	if got := last(read(m, Machine{CPUBusy: 3000, CPUTotal: 4200, MemoryUsed: 9, MemorySize: 3, DiskUsed: 9, DiskSize: 3})); !strings.Contains(got, "CPU 100% · memory 100% of 0 MiB · disk 100% of 0 MiB") {
		t.Errorf("over: %s", got)
	}
	if bytes(1843*gib) != "1.8 TiB" || bytes(1023*gib) != "1023 GiB" {
		t.Errorf("%s %s", bytes(1843*gib), bytes(1023*gib))
	}
}
