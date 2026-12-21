package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/starknet-innovation/troupe/internal/agent"
	"github.com/starknet-innovation/troupe/internal/config"
	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/registry"
	"github.com/starknet-innovation/troupe/internal/secret"
)

var listHelp = help.Render(help.Command{
	Summary: "List this machine's agents: whether each runs, its kit and its sizes.",
	Usage:   []string{"list [flags]"},
	Flags:   []help.Flag{{Name: "json", Desc: "Print JSON.", Default: "a table"}},
	Notes:   []string{"It reads troupe's records, msb's list of VMs and systemd: nothing runs in a VM."},
})

var showHelp = help.Render(help.Command{
	Summary: "Show one agent: whether it runs, its kit, its sizes and the services it has keys for.",
	Usage:   []string{"show AGENT [flags]"},
	Args:    []help.Arg{{Name: "AGENT", Desc: "An agent troupe created."}},
	Flags:   []help.Flag{{Name: "json", Desc: "Print JSON.", Default: "text"}},
})

// The states list and show give an agent, in the order agentState decides them.
const (
	stateDamaged  = "damaged"
	stateUnknown  = "unknown"
	stateNoVM     = "no VM"
	stateFailed   = "failed"
	stateStarting = "starting"
	stateOutside  = "running outside its unit"
	stateRunning  = "running"
	stateStopped  = "stopped"
)

// agentRow is one agent as list prints it. A damaged agent (a record or a kit troupe cannot
// read) has only its name, its state and Error.
type agentRow struct {
	Name         string `json:"name"`
	DisplayName  string `json:"display_name"`
	State        string `json:"state"`
	StartsAtBoot bool   `json:"starts_at_boot"`
	Kit          string `json:"kit"`
	Type         string `json:"type"`
	Version      string `json:"version"`
	CPUs         int    `json:"cpus"`
	MemoryGiB    int    `json:"memory_gib"`
	RootGiB      int    `json:"root_gib"`
	DockerGiB    int    `json:"docker_gib"`
	CreatedAt    string `json:"created_at"`
	Error        string `json:"-"`
}

type damagedRow struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Error string `json:"error"`
}

func (r agentRow) MarshalJSON() ([]byte, error) {
	if r.State == stateDamaged {
		return json.Marshal(damagedRow{r.Name, r.State, r.Error})
	}
	type plain agentRow // without this method
	return json.Marshal(plain(r))
}

// vmList is msb's list of VMs, read once for a whole listing; err says it could not be read.
type vmList struct {
	listed map[string]msb.Record
	err    error
}

func (e env) vms() vmList {
	// A listing only reads: it never downloads microsandbox, which a machine that has it not
	// has no VM to list with.
	if !msb.Present() {
		return vmList{err: errors.New("microsandbox is not installed")}
	}
	// No log: a dashboard may list every few seconds, and nothing would ever clear the file.
	listed, err := msb.Runner{Log: os.DevNull}.List(e.ctx)
	return vmList{listed, err}
}

// agentState is the first of these that holds: msb's list unreadable, no VM of that name, a
// failed unit (or one systemd keeps starting again, which never reads as failed by itself), a
// unit still starting, a VM running while its unit is down (one a run that was cut left, which
// has none of the agent's keys), a running VM; else the agent is stopped.
func agentState(v vmList, name string, unit agent.Unit) string {
	vm, has := v.listed[name]
	switch {
	case v.err != nil:
		return stateUnknown
	case !has:
		return stateNoVM
	case unit.Active == "failed" || unit.Sub == "auto-restart":
		return stateFailed
	case unit.Active == "activating":
		return stateStarting
	case vm.Status == "running" && unit.Active == "inactive":
		return stateOutside
	case vm.Status == "running":
		return stateRunning
	}
	return stateStopped
}

// row describes one agent from its record, msb's list and its unit: nothing is asked of its VM.
func row(reg registry.Registry, v vmList, name string) agentRow {
	rec, err := reg.Record(name)
	if err != nil {
		// The reason without the paths and the name the row already has.
		reason := strings.ReplaceAll(err.Error(), filepath.Join(reg.Data, "agents", name)+"/", "")
		return agentRow{Name: name, State: stateDamaged, Error: strings.TrimPrefix(reason, name+": ")}
	}
	unit := agent.UnitStatus(name)
	return agentRow{Name: name, DisplayName: displayName(reg, name), State: agentState(v, name, unit), StartsAtBoot: unit.AtBoot,
		Kit: rec.Reference, Type: rec.Type, Version: rec.Version, CPUs: rec.CPUs, MemoryGiB: rec.MemoryGiB,
		RootGiB: rec.RootGiB, DockerGiB: rec.DockerGiB, CreatedAt: rec.CreatedAt}
}

// rows is every agent, sorted. Unlike Registry.Names it keeps an agent whose record or kit
// cannot be read, as a damaged row: a listing that left it out would read as if it were gone.
func rows(e env) ([]agentRow, error) {
	reg := e.registry()
	names, err := listed(reg)
	if err != nil {
		return nil, err
	}
	found := []agentRow{}
	if len(names) == 0 {
		return found, nil // and msb is not asked
	}
	v := e.vms()
	for _, name := range names {
		found = append(found, row(reg, v, name))
	}
	return found, nil
}

// listed names every agent, sorted, the damaged ones too: every folder that holds a record.
func listed(reg registry.Registry) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(reg.Data, "agents"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		var unknown registry.UnknownAgentError
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		// A folder without a record is not an agent.
		if _, err := reg.Record(entry.Name()); errors.As(err, &unknown) {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

// day is a record's creation time as a date in the owner's zone (the timezone setting); the
// text as recorded when it is not a time.
func day(created string) string {
	t, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return created
	}
	zone := time.Local
	if machine, err := config.LoadMachine(); err == nil {
		zone = machine.Location()
	}
	return t.In(zone).Format("2006-01-02")
}

func gib(n int) string { return fmt.Sprintf("%d GiB", n) }

func listCommand(e env, args []string) int {
	if helpRequested(args) {
		fmt.Fprint(e.out, listHelp)
		return 0
	}
	var asJSON bool
	rest, code, ok := subcommand(e, "list", listHelp, args, func(set *flag.FlagSet) {
		set.BoolVar(&asJSON, "json", false, "print JSON")
	})
	if !ok {
		return code
	}
	if len(rest) != 0 {
		return usageError(e, listHelp, "list takes no arguments")
	}
	found, err := rows(e)
	if err != nil {
		return fail(e, err)
	}
	if asJSON {
		return printJSON(e, found)
	}
	if len(found) == 0 {
		fmt.Fprintln(e.out, "No agents yet. Create one with: troupe create")
		return 0
	}
	// A damaged row has a reason in place of the columns, so it must not set their widths.
	cells := [][]string{{"AGENT", "STATE", "KIT", "CPUS", "MEMORY", "DISK", "DOCKER", "CREATED"}}
	for _, r := range found {
		if r.State == stateDamaged {
			cells = append(cells, []string{r.Name, r.State, r.Error})
			continue
		}
		docker := "none"
		if r.DockerGiB > 0 {
			docker = gib(r.DockerGiB)
		}
		cells = append(cells, []string{r.Name, r.State, r.Type + " " + r.Version, fmt.Sprint(r.CPUs),
			gib(r.MemoryGiB), gib(r.RootGiB), docker, day(r.CreatedAt)})
	}
	widths := make([]int, len(cells[0]))
	for _, line := range cells {
		for i, cell := range line {
			if i < 2 || len(line) == len(widths) {
				widths[i] = max(widths[i], utf8.RuneCountInString(cell))
			}
		}
	}
	for _, line := range cells {
		var b strings.Builder
		for i, cell := range line {
			if i == len(line)-1 {
				b.WriteString(cell)
				break
			}
			b.WriteString(cell + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(cell)+2))
		}
		fmt.Fprintln(e.out, b.String())
	}
	return 0
}

// shown is one agent as show prints it: its row, and what its kit and its keys add.
type shown struct {
	agentRow
	Hermes   string   `json:"hermes"`
	Base     string   `json:"base"`
	Folder   string   `json:"folder"`
	Services []string `json:"services"`
	// NoKeys are the services the kit declares that the agent was given no key for.
	NoKeys []string `json:"services_without_keys"`
}

// MarshalJSON is here because agentRow's own would otherwise be promoted and print the row only.
func (s shown) MarshalJSON() ([]byte, error) {
	type plain agentRow
	return json.Marshal(struct {
		plain
		Hermes   string   `json:"hermes"`
		Base     string   `json:"base"`
		Folder   string   `json:"folder"`
		Services []string `json:"services"`
		NoKeys   []string `json:"services_without_keys"`
	}{plain(s.agentRow), s.Hermes, s.Base, s.Folder, s.Services, s.NoKeys})
}

// describe is one agent as show prints it and watch draws it. vms is asked only for an agent
// whose record can be read.
func describe(reg registry.Registry, name string, vms func() vmList) (shown, error) {
	rec, err := reg.Record(name)
	if err != nil {
		return shown{}, err
	}
	base := registry.KitFolder(reg.Data, rec.Reference)
	s := shown{agentRow: row(reg, vms(), name), Base: base, Folder: filepath.Join(reg.Data, "agents", name),
		Services: append([]string{}, rec.Services...), NoKeys: []string{}}
	if kit, err := registry.ReadPublished(base); err == nil {
		s.Hermes = kit.Hermes
	}
	if declared, err := secret.KitServices(base); err == nil {
		has := map[string]bool{}
		for _, service := range rec.Services {
			has[service] = true
		}
		for _, d := range declared {
			if !has[d.Name] {
				s.NoKeys = append(s.NoKeys, d.Name)
			}
		}
	}
	return s, nil
}

func showCommand(e env, args []string) int {
	if helpRequested(args) {
		fmt.Fprint(e.out, showHelp)
		return 0
	}
	var asJSON bool
	rest, code, ok := subcommand(e, "show", showHelp, args, func(set *flag.FlagSet) {
		set.BoolVar(&asJSON, "json", false, "print JSON")
	})
	if !ok {
		return code
	}
	if len(rest) != 1 {
		return usageError(e, showHelp, "show takes one agent")
	}
	name, reg := rest[0], e.registry()
	s, err := describe(reg, name, e.vms)
	if err != nil {
		var unknown registry.UnknownAgentError
		if !errors.As(err, &unknown) {
			// As list says it: the reason, without the path of the agent's folder.
			fmt.Fprintf(e.err, "troupe: %s is damaged: %s\n", name, row(reg, vmList{}, name).Error)
			return 1
		}
		return fail(e, err)
	}
	if asJSON {
		return printJSON(e, s)
	}
	state := s.State
	if s.StartsAtBoot {
		state += ", starts at boot"
	}
	kit := s.Kit
	if s.Hermes != "" {
		kit += " (ships Hermes " + s.Hermes + ")"
	}
	disk := gib(s.RootGiB) + " root, no Docker disk"
	if s.DockerGiB > 0 {
		disk = gib(s.RootGiB) + " root, " + gib(s.DockerGiB) + " Docker"
	}
	lines := [][2]string{{"Name", s.DisplayName + " (" + s.Name + ")"}, {"State", state}, {"Kit", kit},
		{"Created", day(s.CreatedAt)}, {"CPUs", fmt.Sprint(s.CPUs)}, {"Memory", gib(s.MemoryGiB)}, {"Disk", disk},
		{"Services", orNone(s.Services)}}
	if len(s.NoKeys) > 0 {
		lines = append(lines, [2]string{"No keys", strings.Join(s.NoKeys, ", ")})
	}
	lines = append(lines, [2]string{"Folder", s.Folder}, [2]string{"Kit files", s.Base})
	for _, line := range lines {
		fmt.Fprintf(e.out, "%-10s %s\n", line[0]+":", line[1])
	}
	return 0
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

func printJSON(e env, value any) int {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fail(e, err)
	}
	fmt.Fprintf(e.out, "%s\n", data)
	return 0
}
