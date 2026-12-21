package watch

import (
	"fmt"
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

var (
	dim    = lipgloss.NewStyle().Faint(true)
	bold   = lipgloss.NewStyle().Bold(true)
	green  = lipgloss.NewStyle().Foreground(lipgloss.Green)
	amber  = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	red    = lipgloss.NewStyle().Foreground(lipgloss.Red)
	chosen = lipgloss.NewStyle().Reverse(true)
)

// View draws the whole terminal: a line on top, the panes, a line below.
func (m Model) View() tea.View {
	v := tea.NewView(strings.Join(m.lines(), "\n"))
	v.AltScreen = true
	v.WindowTitle = "troupe watch"
	return v
}

// lines is the screen, one string per terminal line, each exactly as wide as the terminal.
func (m Model) lines() []string {
	if m.width < 20 || m.height < 5 {
		return []string{cut("troupe watch needs a larger terminal", max(m.width, 0))}
	}
	out := []string{m.top()}
	body := m.height - 2
	switch {
	case !m.loaded:
		out = append(out, box("Agents", "", []string{dim.Render("Reading the agents…")}, m.width, body)...)
	case len(m.snap.Agents) == 0:
		out = append(out, box("Agents", "", []string{"No agents yet. Create one with: troupe create"}, m.width, body)...)
	case m.width < narrow && m.opened:
		out = append(out, m.detail(m.width, body)...)
	case m.width < narrow:
		out = append(out, m.list(m.width, body)...)
	default:
		left := m.listWidth()
		list, detail := m.list(left, body), m.detail(m.width-left, body)
		for i := range list {
			out = append(out, list[i]+detail[i])
		}
	}
	return append(out, m.bottom())
}

func (m Model) top() string {
	running := 0
	for _, a := range m.snap.Agents {
		if a.up() {
			running++
		}
	}
	title := " troupe"
	if m.snap.Host != "" {
		title += " · " + m.snap.Host
	}
	right := ""
	if m.loaded {
		right = fmt.Sprintf("%s, %d running   %s ", count(len(m.snap.Agents), "agent"), running, m.snap.At.Format("15:04:05"))
	}
	return spread(bold.Render(title), dim.Render(right), m.width)
}

func (m Model) bottom() string {
	keys := " ↑↓ select   q quit"
	switch {
	case m.width < narrow && m.opened:
		keys = " esc back   ↑↓ select   q quit"
	case m.width < narrow:
		keys = " ↑↓ select   enter open   q quit"
	}
	// The host's figures with their sizes, else without, else not at all: the keys matter more.
	// Which one fits is decided with every figure at its widest, so the line does not change
	// its form from one read to the next as a figure gains or loses a digit.
	for _, sized := range []bool{true, false} {
		if lipgloss.Width(keys)+lipgloss.Width(m.machine(sized, true))+2 <= m.width {
			return spread(dim.Render(keys), m.machine(sized, false), m.width)
		}
	}
	return spread(dim.Render(keys), "", m.width)
}

// machine is the host's part of the last line: the share in use of its CPUs, its memory and
// the disk that holds the VMs, each colored as a bar would be, with its size when sized. A
// figure that could not be read is left out; the CPU's needs two reads and is "-" until then.
// widest draws every share as 100%, for measuring.
func (m Model) machine(sized, widest bool) string {
	if !m.loaded {
		return ""
	}
	c := m.snap.Machine
	figure := func(name string, share float64, size string) string {
		if widest {
			share = 1
		}
		if share < 0 {
			return dim.Render(name + " -")
		}
		text := dim.Render(name+" ") + level(share).Render(fmt.Sprintf("%.0f%%", share*100))
		if sized && size != "" {
			text += dim.Render(" of " + size)
		}
		return text
	}
	cores := ""
	if c.Cores > 0 {
		cores = fmt.Sprint(c.Cores)
	}
	figures := []string{figure("CPU", m.cpu, cores)}
	if c.MemorySize > 0 {
		figures = append(figures, figure("memory", float64(min(c.MemoryUsed, c.MemorySize))/float64(c.MemorySize), bytes(c.MemorySize)))
	}
	if c.DiskSize > 0 {
		figures = append(figures, figure("disk", float64(min(c.DiskUsed, c.DiskSize))/float64(c.DiskSize), bytes(c.DiskSize)))
	}
	return dim.Render("host: ") + strings.Join(figures, dim.Render(" · ")) + " "
}

// level is the color of a share in use: green, amber from 75%, red from 90%, by the percent
// as it is printed (89.6% reads 90% and is red).
func level(share float64) lipgloss.Style {
	switch percent := math.Round(share * 100); {
	case percent >= 90:
		return red
	case percent >= 75:
		return amber
	}
	return green
}

// listWidth fits the longest name and its figure, within a third of a wide terminal.
func (m Model) listWidth() int {
	longest := 0
	for _, a := range m.snap.Agents {
		longest = max(longest, lipgloss.Width(a.Display))
	}
	return min(max(longest+18, 26), max(m.width/3, 26))
}

func (m Model) list(width, height int) []string {
	inner, rows := width-4, height-2
	// The window of rows that holds the selection.
	first := 0
	if i := m.index(); i >= rows {
		first = i - rows + 1
	}
	var lines []string
	for i := first; i < len(m.snap.Agents) && len(lines) < rows; i++ {
		a := m.snap.Agents[i]
		mark, style := mark(a)
		// A VM that runs shows its CPU, whatever its state is called: the mark and the detail
		// say the rest. The name keeps its room; a long state is what gets cut.
		figure := a.State
		if a.Live != nil {
			figure = fmt.Sprintf("%.2f CPU", a.Live.CPU)
		}
		figure = cut(figure, max(inner-2-min(lipgloss.Width(a.Display), inner/2)-1, 4))
		name := cut(a.Display, max(inner-2-lipgloss.Width(figure)-1, 4))
		line := spread(mark+" "+name, figure, inner)
		switch {
		case a.Name == m.selected:
			line = chosen.Render(line)
		case a.State == Running:
			line = style.Render(mark) + strings.TrimPrefix(line, mark)
		default:
			line = style.Render(line) // dimmed when stopped, red when failed or damaged
		}
		lines = append(lines, line)
	}
	return box("Agents", "", lines, width, height)
}

// mark is an agent's sign in the list, and the color its state has everywhere.
func mark(a Agent) (string, lipgloss.Style) {
	switch a.State {
	case Running:
		return "●", green
	case Failed, Damaged:
		return "✕", red
	case Stopped, "no VM":
		return "○", dim
	}
	return "◐", amber // starting, unknown, running outside its unit
}

func (m Model) detail(width, height int) []string {
	i := m.index()
	if i < 0 {
		return box("", "", nil, width, height)
	}
	a := m.snap.Agents[i]
	inner := width - 4
	_, style := mark(a)
	state := a.State
	if a.Live != nil && a.Live.Uptime > 0 {
		state += " · " + uptime(a.Live.Uptime)
	}
	if a.State == Damaged {
		lines := []string{red.Render("troupe cannot read this agent:"), ""}
		lines = append(lines, wrap(a.Reason, inner)...)
		return box(a.Display, style.Render(state), lines, width, height)
	}
	kit := a.Kit
	if a.Hermes != "" {
		kit += " (ships Hermes " + a.Hermes + ")"
	}
	boot := "no"
	if a.AtBoot {
		boot = "yes"
	}
	lines := []string{field("Kit", kit), field("Created", a.Created), field("At boot", boot), ""}
	graph := max(inner-11, 4)
	if l := a.Live; l != nil {
		lines = append(lines, field("CPU", fmt.Sprintf("%.2f of %d", l.CPU, l.CPUs)),
			field("", green.Render(spark(m.history[a.Name], graph))))
		lines = append(lines, meter("Memory", l.MemoryUsed, l.MemoryLimit, graph)...)
		lines = append(lines, meter("Disk", l.DiskUsed, l.DiskSize, graph)...)
	} else {
		lines = append(lines, field("CPUs", fmt.Sprint(a.CPUs)), field("Memory", fmt.Sprintf("%d GiB", a.MemoryGiB)),
			field("Disk", fmt.Sprintf("%d GiB", a.RootGiB)))
	}
	docker := "none"
	if a.DockerGiB > 0 {
		docker = fmt.Sprintf("%d GiB disk", a.DockerGiB)
	}
	lines = append(lines, field("Docker", docker), "")
	lines = append(lines, fields("Services", orNone(a.Services), inner)...)
	if len(a.NoKeys) > 0 {
		lines = append(lines, fields("No keys", strings.Join(a.NoKeys, ", "), inner)...)
	}
	return box(a.Display, style.Render(state), lines, width, height)
}

func field(name, value string) string {
	return dim.Render(fmt.Sprintf("%-10s", name)) + " " + value
}

// fields is a field whose value may need more than one line: the further lines sit under the
// value, so a long list of services is shown whole.
func fields(name, value string, width int) []string {
	var lines []string
	for i, part := range wrap(value, width-11) {
		if i > 0 {
			name = ""
		}
		lines = append(lines, field(name, part))
	}
	return lines
}

// meter is a figure and its bar, in the color of its level.
// A size of zero is a figure msb did not report: it says so and draws no bar.
func meter(name string, used, size uint64, width int) []string {
	if size == 0 {
		return []string{field(name, "-")}
	}
	used = min(used, size)
	share := float64(used) / float64(size)
	style := level(share)
	width = max(width-6, 4)
	full := int(share*float64(width) + 0.5)
	bar := style.Render(strings.Repeat("█", full)) + dim.Render(strings.Repeat("░", width-full))
	return []string{field(name, bytes(used)+" of "+bytes(size)), field("", fmt.Sprintf("%s %4.0f%%", bar, share*100))}
}

// spark draws the last width shares (0 to 1), the newest on the right.
func spark(shares []float64, width int) string {
	const levels = "▁▂▃▄▅▆▇█"
	if len(shares) > width {
		shares = shares[len(shares)-width:]
	}
	var b strings.Builder
	b.WriteString(strings.Repeat(" ", width-len(shares)))
	for _, share := range shares {
		level := 0
		if share > 0 { // false for a NaN, which would index out of range
			level = int(min(share, 1) * 7.999)
		}
		b.WriteString(string([]rune(levels)[level]))
	}
	return b.String()
}

// box frames lines in width by height, with a title on its top edge and a note on the right
// of it. Lines past the height are dropped; every returned line is width wide.
func box(title, note string, lines []string, width, height int) []string {
	inner := width - 4
	// A note that leaves no room for the title is dropped: the title says whose pane it is.
	if lipgloss.Width(note)+12 > inner {
		note = ""
	}
	head := "╭"
	if title != "" {
		head += " " + bold.Render(cut(title, max(inner-lipgloss.Width(note)-3, 4))) + " "
	}
	tail := "╮"
	if note != "" {
		tail = " " + note + " ╮"
	}
	fill := max(width-lipgloss.Width(head)-lipgloss.Width(tail), 0)
	out := []string{pad(head+strings.Repeat("─", fill)+tail, width)}
	for i := 0; i < height-2; i++ {
		line := ""
		if i < len(lines) {
			line = lines[i]
		}
		out = append(out, "│ "+pad(line, inner)+" │")
	}
	return append(out, "╰"+strings.Repeat("─", max(width-2, 0))+"╯")
}

// spread puts left and right at the two ends of width.
func spread(left, right string, width int) string {
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		return pad(left, width)
	}
	return left + strings.Repeat(" ", gap) + right
}

// pad makes a line exactly width wide: cut when longer, spaces when shorter.
func pad(line string, width int) string {
	if lipgloss.Width(line) > width {
		line = lipgloss.NewStyle().MaxWidth(width).Render(line)
	}
	return line + strings.Repeat(" ", max(width-lipgloss.Width(line), 0))
}

// cut shortens plain text to width, ending with an ellipsis when it had to.
func cut(text string, width int) string {
	if lipgloss.Width(text) <= width {
		return text
	}
	runes := []rune(text)
	for len(runes) > 0 && lipgloss.Width(string(runes))+1 > width {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

func wrap(text string, width int) []string {
	lines := strings.Split(lipgloss.Wrap(text, max(width, 10), " /"), "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return lines
}

func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// bytes is a size in the unit that reads best: 944 MiB, 2.1 GiB, 371 GiB, 1.8 TiB.
func bytes(n uint64) string {
	const gib = 1 << 30
	switch {
	case n < gib:
		return fmt.Sprintf("%d MiB", n>>20)
	case n < 100*gib:
		return fmt.Sprintf("%.1f GiB", float64(n)/gib)
	case n >= 1024*gib:
		return fmt.Sprintf("%.1f TiB", float64(n)/(1024*gib))
	}
	return fmt.Sprintf("%d GiB", n/gib)
}

func uptime(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd %dh", d/(24*time.Hour), d%(24*time.Hour)/time.Hour)
	case d >= time.Hour:
		return fmt.Sprintf("%dh %dm", d/time.Hour, d%time.Hour/time.Minute)
	case d >= time.Minute:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return fmt.Sprintf("%ds", d/time.Second)
}
