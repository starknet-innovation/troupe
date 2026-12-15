package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/starknet-innovation/troupe/internal/budget"
	"github.com/starknet-innovation/troupe/internal/msb"
	"github.com/starknet-innovation/troupe/internal/progress"
)

// budgetHost fakes a 29 GiB machine (27 GiB for agents) where msb runs one VM of 10 GiB, other,
// and lists a stopped one, grace; it returns the runner and the printer's output.
func budgetHost(t *testing.T) (msb.Runner, *progress.Printer, *bytes.Buffer) {
	t.Helper()
	return budgetHostIn(t, t.TempDir())
}

// budgetHostIn's fake msb answers ls from ls.json when dir holds one, and inspect NAME from
// inspect-NAME.json, failing for a VM that has none.
func budgetHostIn(t *testing.T, dir string) (msb.Runner, *progress.Printer, *bytes.Buffer) {
	t.Helper()
	write := func(name, text string, mode os.FileMode) {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		os.WriteFile(filepath.Join(dir, name), []byte(text), mode)
	}
	write("meminfo", "MemTotal: 30408704 kB\n", 0o644)
	write("inspect-other.json", `{"config":{"resources":{"cpus":6,"memory_mib":10240}}}`, 0o644)
	write("inspect-grace.json", `{"config":{"resources":{"cpus":8,"memory_mib":12288}}}`, 0o644)
	write("msb", `#!/bin/sh
d=$(dirname "$0")
case "$1" in
  ls) cat "$d/ls.json" 2>/dev/null || echo '[{"name":"other","created_at":"2026-01-02T03:04:05Z","status":"Running"},{"name":"grace","created_at":"2026-01-03T03:04:05Z","status":"Stopped"}]' ;;
  inspect) cat "$d/inspect-$2.json" 2>/dev/null || exit 1 ;;
esac
`, 0o755)
	originalUp := unitUp
	unitUp = func(name string) bool { _, err := os.Stat(filepath.Join(dir, "up-"+name)); return err == nil }
	t.Cleanup(func() { unitUp = originalUp })
	original := budgetPaths
	budgetPaths = func() budget.Paths {
		return budget.Paths{Meminfo: filepath.Join(dir, "meminfo"), Home: filepath.Join(dir, "home")}
	}
	t.Cleanup(func() { budgetPaths = original })
	// 16 cores whatever the machine running the tests has: the real count would decide the CPU
	// lines.
	originalMeasure := budgetMeasure
	budgetMeasure = func(p budget.Paths) budget.Host { h := budget.Measure(p); h.Cores = 16; return h }
	t.Cleanup(func() { budgetMeasure = originalMeasure })
	var out bytes.Buffer
	printer := &progress.Printer{Agent: "Jane", Out: &out, Err: &out, Now: time.Now}
	return msb.Runner{Binary: filepath.Join(dir, "msb"), Log: filepath.Join(dir, "log")}, printer, &out
}

func TestTheBudgetPassesWhatFits(t *testing.T) {
	runner, printer, out := budgetHost(t)
	e := env{ctx: context.Background(), out: out, err: out}
	if err := checkBudget(e, runner, printer, budget.Want{Name: "jane", CPUs: 4, MemoryGiB: 8}, confirmBudget); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(out.String(), "Over budget") {
		t.Fatalf("output %s", out)
	}
}

func TestOverBudgetAsksAndForceConfirms(t *testing.T) {
	// 10+1.25 running, plus 15+1.25 asked: 27.5 GiB against 27.
	want := budget.Want{Name: "jane", CPUs: 4, MemoryGiB: 15}
	runner, printer, out := budgetHost(t)
	e := env{ctx: context.Background(), out: out, err: out}
	if err := checkBudget(e, runner, printer, want, forcedBudget); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "Over budget. Memory: 28 GiB committed, 27 GiB available, 1 GiB over") ||
		!strings.Contains(out.String(), "Continuing anyway (--force)") {
		t.Fatalf("output %s", out)
	}
	// Without --force and no terminal to answer on, the answer is no.
	if _, err := os.Open("/dev/tty"); err == nil {
		t.Skip("a terminal is attached; the prompt would wait for it")
	}
	runner, printer, out = budgetHost(t)
	if err := checkBudget(env{ctx: context.Background(), out: out, err: out}, runner, printer, want, confirmBudget); !errors.Is(err, budget.ErrDeclined) {
		t.Fatalf("err %v\n%s", err, out)
	}
}

func TestAnAgentLargerThanTheMachineIsRefusedEvenWithForce(t *testing.T) {
	runner, printer, out := budgetHost(t)
	e := env{ctx: context.Background(), out: out, err: out}
	err := checkBudget(e, runner, printer, budget.Want{Name: "jane", CPUs: 4, MemoryGiB: 40}, forcedBudget)
	if err == nil || !strings.Contains(err.Error(), "jane alone needs 42 GiB of memory") {
		t.Fatalf("err %v", err)
	}
}

// A check that changes nothing (recreate --check) reports over budget as a refusal, never asks.
func TestACheckReportsOverBudgetWithoutAsking(t *testing.T) {
	runner, printer, out := budgetHost(t)
	err := checkBudget(env{ctx: context.Background(), out: out, err: out}, runner, printer, budget.Want{Name: "jane", CPUs: 4, MemoryGiB: 15}, reportBudget)
	if !errors.Is(err, budget.ErrOver) {
		t.Fatalf("err %v", err)
	}
}

// A VM whose unit is up counts as running even while its VM is momentarily stopped.
func TestAnAgentWhoseUnitIsUpCounts(t *testing.T) {
	dir := t.TempDir()
	runner, printer, out := budgetHostIn(t, dir)
	os.WriteFile(filepath.Join(dir, "up-grace"), nil, 0o644)
	// other 10+1.25 and grace 12+1.25 run: jane's 4+1.25 makes 29.75 GiB against 27.
	err := checkBudget(env{ctx: context.Background(), out: out, err: out}, runner, printer, budget.Want{Name: "jane", CPUs: 4, MemoryGiB: 4}, reportBudget)
	if !errors.Is(err, budget.ErrOver) {
		t.Fatalf("err %v\n%s", err, out)
	}
}

// A running VM whose size msb does not report is refused: never counted as nothing.
func TestAnUnreadableSizeIsRefused(t *testing.T) {
	dir := t.TempDir()
	runner, printer, out := budgetHostIn(t, dir)
	os.Remove(filepath.Join(dir, "inspect-other.json"))
	err := checkBudget(env{ctx: context.Background(), out: out, err: out}, runner, printer, budget.Want{Name: "jane", CPUs: 1, MemoryGiB: 1}, forcedBudget)
	if err == nil || !strings.Contains(err.Error(), "the size of the running VM other could not be read") {
		t.Fatalf("err %v", err)
	}
}

// A stopped VM that msb cannot inspect is still listed, at no size: it commits nothing, and the
// budget is checked without it. Once its unit is up it counts as running, and is refused.
func TestAStoppedVMWithoutSizesIsListedAndARunningOneRefused(t *testing.T) {
	dir := t.TempDir()
	runner, _, out := budgetHostIn(t, dir)
	os.Remove(filepath.Join(dir, "inspect-grace.json"))
	e := env{ctx: context.Background(), out: out, err: out}
	listed, err := vms(e, runner)
	if err != nil || len(listed) != 2 {
		t.Fatalf("%+v %v", listed, err)
	}
	for _, vm := range listed {
		want := budget.VM{Name: "other", CPUs: 6, MemoryMiB: 10240, Running: true}
		if vm.Name == "grace" {
			want = budget.VM{Name: "grace"}
		}
		if vm != want {
			t.Errorf("%+v, want %+v", vm, want)
		}
	}
	os.WriteFile(filepath.Join(dir, "up-grace"), nil, 0o644)
	if _, err := vms(e, runner); err == nil || !strings.Contains(err.Error(), "the size of the running VM grace could not be read") {
		t.Fatalf("err %v", err)
	}
}
