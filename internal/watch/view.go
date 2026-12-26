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
	dim   = lipgloss.NewStyle().Faint(true)
	bold  = lipgloss.NewStyle().Bold(true)
	green = lipgloss.NewStyle().Foreground(lipgloss.Green)
	amber = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	red   = lipgloss.NewStyle().Foreground(lipgloss.Red)
	plain = lipgloss.NewStyle()
)

// Nothing on the screen moves as figures change: a figure's column is as wide as the widest it
// can hold, whatever it holds now, and a problem goes to lines kept for it, never between two
// rows. Only the terminal's size and the names and versions of the VMs and kits decide where
// things are; those of an unusual length widen their column.

// View draws the whole terminal.
func (m Model) View() tea.View {
	v := tea.NewView(strings.Join(m.lines(), "\n"))
	v.AltScreen = true
	v.WindowTitle = "troupe watch"
	return v
}

// lines is the screen, one string per terminal line, each exactly as wide as the terminal: the
// machine's name, the agents and Labs, then from the bottom up the host, the problems, the kits.
func (m Model) lines() []string {
	if m.width < 20 || m.height < 5 {
		return []string{cut("troupe watch needs a larger terminal", max(m.width, 0))}
	}
	p := m.parts()
	out := []string{m.top()}
	if !m.loaded {
		out = append(out, dim.Render(" Reading the agents…"))
	} else {
		l := m.layout()
		out = append(out, l.header())
		rows := m.rows(l)
		out = append(out, rows[m.scroll:min(m.scroll+p.rows, len(rows))]...)
	}
	for len(out) < 2+p.rows {
		out = append(out, "")
	}
	if p.kits {
		out = append(out, m.kits()...)
	}
	if p.gap {
		out = append(out, "")
	}
	out = append(append(out, m.problems(p.problems)...), m.bottom())
	for i := range out {
		out[i] = pad(out[i], m.width)
	}
	return out
}

// parts is how the terminal's height is shared out. The kits and then the room for problems
// shrink before the agents have fewer than four lines.
type parts struct {
	rows, problems int
	kits, gap      bool
}

func (m Model) parts() parts {
	const least = 4
	rest := m.height - 3 // the top line, the column names and the host
	p := parts{problems: 3, gap: true, kits: m.snap.Kits != nil}
	kits := 2 + len(m.snap.Kits)
	if p.kits && rest-4-kits < least {
		p.kits = false
	}
	if rest-4 < least {
		p.problems, p.gap = 1, false
	}
	p.rows = rest - p.problems
	if p.gap {
		p.rows--
	}
	if p.kits {
		p.rows -= kits
	}
	return p
}

// overflow is how many lines of the agents and Labs do not fit.
func (m Model) overflow() int {
	if !m.loaded || m.width < 20 || m.height < 5 {
		return 0
	}
	return max(len(m.rows(m.layout()))-m.parts().rows, 0)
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

// How a memory or a disk is drawn: "██░░  6.2/12G", "6.2/12G" or "52%".
const (
	bars = iota
	sizes
	percents
)

// layout is the table's columns: their widths, zero for one left out.
type layout struct {
	name, kit, version, state, cpu, memory, disk, docker int

	figures, gap int
}

const (
	sizeWidth = 8 // 99.9/99G, 999/999G, 1.5/1.8T
	barWidth  = 4
)

// layout is the fullest form of the table the terminal has room for.
func (m Model) layout() layout {
	base := layout{name: 14, kit: 9, version: 8, state: 8, cpu: 4}
	for _, rows := range [][]Agent{m.snap.Agents, m.snap.Labs} {
		for _, a := range rows {
			base.name = max(base.name, min(lipgloss.Width(a.Name), 24))
			base.kit = max(base.kit, min(lipgloss.Width(a.Type), 16))
			base.version = max(base.version, min(lipgloss.Width(a.Version), 14))
		}
	}
	for _, k := range m.snap.Kits {
		base.name = max(base.name, min(lipgloss.Width(k.Name), 24))
		base.version = max(base.version, min(max(lipgloss.Width(k.Version), lipgloss.Width(k.Hermes)), 14))
	}
	base.kit = max(base.kit, base.version) // the kits' own version stands under it
	base.version += 2                      // the arrow
	form := func(figures, gap int, state, kit bool) layout {
		l := base
		l.figures, l.gap = figures, gap
		switch figures {
		case bars:
			l.memory, l.disk, l.docker = barWidth+1+sizeWidth, barWidth+1+sizeWidth, barWidth+2+sizeWidth
		case sizes:
			l.memory, l.disk, l.docker = sizeWidth, sizeWidth, 1+sizeWidth
		default:
			l.memory, l.disk, l.docker = 4, 4, 5
		}
		if !state {
			l.state = 0
		}
		if !kit {
			l.kit = 0
		}
		return l
	}
	forms := []layout{form(bars, 2, true, true), form(sizes, 2, true, true), form(percents, 2, true, true),
		form(percents, 1, true, true), form(percents, 1, false, true), form(percents, 1, false, false)}
	for _, l := range forms {
		if l.width() <= m.width {
			return l
		}
	}
	last := forms[len(forms)-1]
	last.name = max(last.name-(last.width()-m.width), 6)
	return last
}

func (l layout) widths() []int {
	return []int{l.name, l.kit, l.version, l.state, l.cpu, l.memory, l.disk, l.docker}
}

func (l layout) width() int {
	total := 1
	for i, w := range l.widths() {
		if w > 0 && i > 0 {
			total += l.gap
		}
		total += w
	}
	return total
}

// line puts one cell in each column, leaving out the columns the layout has no room for.
func (l layout) line(cells ...string) string {
	var b strings.Builder
	b.WriteString(" ")
	for i, w := range l.widths() {
		if w == 0 || i >= len(cells) {
			continue
		}
		if i > 0 {
			b.WriteString(strings.Repeat(" ", l.gap))
		}
		b.WriteString(pad(cells[i], w))
	}
	return b.String()
}

func (l layout) header() string {
	memory, docker := "MEMORY", "DOCKER"
	if l.figures == percents {
		memory, docker = " MEM", " DOCK"
	}
	return dim.Render(l.line("AGENTS", "KIT", "VERSION", "STATE", " CPU", memory, "DISK", docker))
}

// rows is the agents, then the Labs, one line each.
func (m Model) rows(l layout) []string {
	var out []string
	for _, a := range m.snap.Agents {
		out = append(out, l.row(a))
	}
	switch {
	case m.snap.Unlisted != "":
		out = append(out, red.Render(cut(" The agents cannot be listed: "+m.snap.Unlisted, m.width)))
	case len(m.snap.Agents) == 0:
		out = append(out, dim.Render(cut(" No agents yet. Create one with: troupe create", m.width)))
	}
	if m.snap.Labs != nil {
		out = append(out, "", dim.Render(" LABS"))
		for _, a := range m.snap.Labs {
			out = append(out, l.row(a))
		}
		if len(m.snap.Labs) == 0 {
			out = append(out, dim.Render(" none"))
		}
	}
	return out
}

func (l layout) row(a Agent) string {
	style, state := plain, a.State
	color := amber // starting, unknown, no VM, running outside its unit
	switch a.State {
	case Running:
		color = green
		if a.Live != nil && a.Live.Uptime > 0 {
			state = "up " + uptime(a.Live.Uptime)
		}
	case Outside:
		state = "no unit"
	case Failed, Damaged:
		color = red
	case Stopped:
		style, color = dim, dim
	}
	cells := []string{style.Render(cut(a.Name, l.name)), style.Render(cut(a.Type, max(l.kit, 1))),
		arrow(a.Version, a.Newer, l.version, style), color.Render(cut(state, max(l.state, 1)))}
	if f := a.Live; f != nil {
		cpu := "   -"
		if f.CPUs > 0 && f.CPU >= 0 { // false for a NaN too
			share := min(f.CPU/float64(f.CPUs), 1)
			cpu = level(share).Render(percent(share))
		}
		cells = append(cells, cpu, l.figure(f.MemoryUsed, f.MemoryLimit, ""), l.figure(f.DiskUsed, f.DiskSize, ""))
		if f.Docker {
			cells = append(cells, l.figure(f.DockerUsed, f.DockerSize, "~"))
		} else {
			cells = append(cells, dim.Render("none"))
		}
	} else if a.up() {
		cells = append(cells, "   -", l.figure(0, 0, ""), l.figure(0, 0, ""), l.figure(0, 0, "~"))
	}
	return l.line(cells...)
}

// arrow is a version and the mark of a newer one, whose room is kept when there is none: width
// counts it.
func arrow(version string, newer bool, width int, style lipgloss.Style) string {
	version = cut(version, width-2)
	if newer {
		return amber.Render(version + " ↑")
	}
	return style.Render(version)
}

// figure is how much of a size is in use, in the color of its level, with its numbers at the
// right of their column. A size of zero is a figure that could not be read. about goes before
// an estimate.
func (l layout) figure(used, size uint64, about string) string {
	width := sizeWidth + len(about)
	if l.figures == percents {
		width = 4 + len(about)
	}
	right := func(text string) string { return strings.Repeat(" ", max(width-lipgloss.Width(text), 0)) + text }
	if size == 0 {
		if l.figures == bars {
			return strings.Repeat(" ", barWidth+1) + right("-")
		}
		return right("-")
	}
	used = min(used, size)
	share := float64(used) / float64(size)
	style := level(share)
	// An estimate asks for a look and is never an alarm: a Docker disk's file keeps the size of
	// the most it has held, so red would stay after the space was freed.
	if about != "" && math.Round(share*100) >= 90 {
		style = amber
	}
	switch l.figures {
	case percents:
		return style.Render(right(about + strings.TrimSpace(percent(share))))
	case sizes:
		return style.Render(right(about + of(used, size)))
	}
	full := int(share*barWidth + 0.5)
	return style.Render(strings.Repeat("█", full)) + dim.Render(strings.Repeat("░", barWidth-full)) + " " + right(about+of(used, size))
}

// of is "6.2/12G": at most sizeWidth wide, under a thousand TiB.
func of(used, size uint64) string {
	const gib = 1 << 30
	u, s := float64(used)/gib, float64(size)/gib
	switch {
	case math.Round(s) >= 1000 && math.Round(s/1024*10) >= 100:
		return fmt.Sprintf("%.0f/%.0fT", u/1024, s/1024)
	case math.Round(s) >= 1000:
		return fmt.Sprintf("%.1f/%.1fT", u/1024, s/1024)
	case math.Round(s) >= 100:
		return fmt.Sprintf("%.0f/%.0fG", u, s)
	case math.Round(s*10) < 100 && s != math.Trunc(s):
		return fmt.Sprintf("%.1f/%.1fG", u, s)
	}
	return fmt.Sprintf("%.1f/%.0fG", u, s)
}

func percent(share float64) string { return fmt.Sprintf("%3.0f%%", share*100) }

// kits is the published kits, under an empty line and their column names.
func (m Model) kits() []string {
	l := m.layout()
	if l.kit == 0 { // its room is the version's
		l.kit = l.version
	}
	latest := m.snap.LatestHermes
	if latest == "" {
		latest = "unknown"
	}
	names := l.line("KITS", "VERSION", "HERMES") + strings.Repeat(" ", l.gap)
	// Without room for it the arrows still say which kits are behind.
	for _, text := range []string{"latest Hermes ", "latest "} {
		if lipgloss.Width(names+text)+max(lipgloss.Width(latest), len("unknown")) <= m.width {
			names += text + latest
			break
		}
	}
	out := []string{"", dim.Render(names)}
	known := func(version string) string {
		if version == "" {
			return "unknown"
		}
		return version
	}
	for _, k := range m.snap.Kits {
		style := plain
		if k.Version == "" {
			style = dim
		}
		out = append(out, l.line(cut(k.Name, l.name), style.Render(cut(known(k.Version), l.kit)), arrow(known(k.Hermes), k.Newer, l.version, style)))
	}
	return out
}

// problems is what needs a look, in exactly n lines: the agents' first, then the others.
func (m Model) problems(n int) []string {
	var found []string
	add := func(style lipgloss.Style, text string) {
		found = append(found, style.Render(cut(" "+text, m.width)))
	}
	for _, a := range m.snap.Agents {
		switch a.State {
		case Damaged:
			add(red, a.Name+": troupe cannot read this agent: "+a.Reason)
		case Failed:
			add(red, a.Name+": its unit failed")
		}
	}
	for _, a := range m.snap.Agents {
		switch a.State {
		case Outside:
			add(amber, a.Name+": running outside its unit")
		case "no VM":
			add(amber, a.Name+": has no VM")
		}
	}
	for _, notice := range m.snap.Notices {
		add(amber, notice)
	}
	if len(found) > n {
		more := fmt.Sprintf("and %d more", len(found)-n+1)
		if n == 1 {
			more = count(len(found), "problem")
		}
		found = append(found[:n-1], amber.Render(" "+more))
	}
	for len(found) < n {
		found = append(found, "")
	}
	return found
}

// bottom is the keys and the host's figures, in the fullest form there is room for. That is
// decided with every figure at its widest, so the form does not change from one read to the next.
func (m Model) bottom() string {
	keys := " q quit"
	if m.overflow() > 0 {
		keys += "  ↑↓ scroll"
	}
	for form := hostSized; form <= hostShort; form++ {
		room := lipgloss.Width(" q quit  ↑↓ scroll")
		if form == hostShort {
			room, keys = len(" q quit"), " q quit"
		}
		if host := m.machine(form); room+lipgloss.Width(host)+1 <= m.width {
			return spread(dim.Render(keys), host, m.width)
		}
	}
	return dim.Render(" q quit")
}

const (
	hostSized = iota
	hostPlain
	hostShort
)

// machine is the host's part of the last line: the share in use of its CPUs, its memory and
// the disk that holds the VMs, each colored as a row's would be, and its temperatures. Every
// number has room for its widest. A figure the machine never gave is left out, one it no longer
// gives is "-", and so is the CPU's until its second read.
func (m Model) machine(form int) string {
	if !m.loaded {
		return ""
	}
	c := m.snap.Machine
	share := func(name string, used float64, size string) string {
		text := dim.Render(name+" ") + dim.Render("   -")
		if used >= 0 {
			text = dim.Render(name+" ") + level(used).Render(percent(used))
		}
		if form == hostSized && size != "" {
			text += dim.Render(" of " + size)
		}
		return text
	}
	cpu := share("CPU", m.cpu, "")
	if c.CPUTemp.C != 0 {
		cpu += " " + degrees(c.CPUTemp)
	}
	figures := []string{cpu}
	memory, separator := "memory", dim.Render(" · ")
	if form == hostShort {
		memory, separator = "mem", " "
	}
	if c.MemorySize > 0 {
		figures = append(figures, share(memory, m.memory, bytes(c.MemorySize)))
	}
	if c.DiskSize > 0 {
		figures = append(figures, share("disk", m.disk, bytes(c.DiskSize)))
	}
	if c.NVMeTemp.C != 0 && form != hostShort {
		figures = append(figures, dim.Render("NVMe ")+degrees(c.NVMeTemp))
	}
	text := strings.Join(figures, separator) + " "
	if form == hostSized {
		text = dim.Render("host: ") + text
	}
	return text
}

// degrees is a temperature, amber from the limit its device declares. Below zero is unknown.
func degrees(t Temp) string {
	switch {
	case t.C < 0:
		return dim.Render("  -  ")
	case t.Warn > 0 && t.C >= t.Warn:
		return amber.Render(fmt.Sprintf("%3.0f°C", t.C))
	}
	return fmt.Sprintf("%3.0f°C", t.C)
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

func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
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

// uptime is a duration in its largest unit, at most four columns wide under 1000 days.
func uptime(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d >= time.Minute:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return fmt.Sprintf("%ds", d/time.Second)
}
