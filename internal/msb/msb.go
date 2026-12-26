package msb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Record is one VM: msb ls names it, msb inspect adds its sizes and declared secrets.
type Record struct {
	Name string
	// ID is the VM's creation time: msb gives a VM no ID of its own, and a VM removed and
	// created again under one name gets a new one.
	ID string
	// Status is "running" or "stopped"; a VM whose process died is stopped.
	Status string
	// Image is the image the VM was made from, as msb ls names it; "" when it names none.
	Image string
	// Inspected is false when msb inspect failed for this VM: it is listed, its sizes and
	// secrets are unknown, and the other VMs are read all the same.
	Inspected bool
	CPUs      int
	MemoryMiB int
	Secrets   []Secret
}

// Secret is one key msb swaps in for the VM: the variable that holds its placeholder in the VM
// and the hosts a request must be going to.
type Secret struct {
	Env   string
	Hosts []string
}

// ErrInventory means msb ls was not a readable inventory.
var ErrInventory = errors.New("VM inventory unreadable")

type detail struct {
	Config struct {
		Resources struct {
			CPUs      int `json:"cpus"`
			MemoryMiB int `json:"memory_mib"`
		} `json:"resources"`
		Network struct {
			Secrets struct {
				Secrets []struct {
					Env   string `json:"env_var"`
					Hosts []struct {
						Exact string `json:"exact"`
					} `json:"allowed_hosts"`
				} `json:"secrets"`
			} `json:"secrets"`
		} `json:"network"`
	} `json:"config"`
}

// Inventory lists every VM by name, with its sizes and secrets. One VM msb cannot inspect (a
// damaged record) is listed without them instead of hiding the others.
func (r Runner) Inventory(ctx context.Context) (map[string]Record, error) {
	records, err := r.List(ctx)
	for name, record := range records {
		records[name] = r.inspect(ctx, record)
	}
	return records, err
}

// List is msb ls: every VM's name, identity and status, without the sizes and secrets Inventory
// adds. Anything but an array, null included, is
// unreadable, so a mismatched msb never reads as an empty machine.
func (r Runner) List(ctx context.Context) (map[string]Record, error) {
	out, err := r.Output(ctx, Call{Args: []string{"ls", "--format", "json"}, Timeout: 30 * time.Second})
	if err != nil {
		return nil, err
	}
	var listed []struct {
		Name      string `json:"name"`
		Status    string `json:"status"`
		CreatedAt string `json:"created_at"`
		Image     string `json:"image"`
	}
	if err := json.Unmarshal(out, &listed); err != nil || listed == nil {
		return nil, ErrInventory
	}
	records := map[string]Record{}
	for _, l := range listed {
		if _, taken := records[l.Name]; taken || l.Name == "" || l.CreatedAt == "" {
			return nil, fmt.Errorf("%w: msb lists a VM twice or without a name", ErrInventory)
		}
		record := Record{Name: l.Name, ID: l.CreatedAt, Status: "stopped", Image: l.Image}
		if l.Status == "Running" {
			record.Status = "running"
		}
		records[l.Name] = record
	}
	return records, nil
}

func (r Runner) inspect(ctx context.Context, record Record) Record {
	out, err := r.Output(ctx, Call{Args: []string{"inspect", record.Name, "--format", "json"}, Timeout: 30 * time.Second, Private: true})
	var d detail
	if err != nil || json.Unmarshal(out, &d) != nil || d.Config.Resources.CPUs == 0 {
		return record
	}
	record.Inspected = true
	record.CPUs, record.MemoryMiB = d.Config.Resources.CPUs, d.Config.Resources.MemoryMiB
	for _, s := range d.Config.Network.Secrets.Secrets {
		secret := Secret{Env: s.Env}
		for _, h := range s.Hosts {
			secret.Hosts = append(secret.Hosts, h.Exact)
		}
		record.Secrets = append(record.Secrets, secret)
	}
	return record
}

// Gone reports that no VM process of name is left on this host: msb runs each VM as one
// "msb machine --name NAME" process.
func Gone(name string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.Trim(entry.Name(), "0123456789") != "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue // the process ended while being read
		}
		args := strings.Split(string(data), "\x00")
		if len(args) < 4 || filepath.Base(args[0]) != "msb" || args[1] != "machine" {
			continue
		}
		for i := 2; i+1 < len(args); i++ {
			if args[i] == "--name" && args[i+1] == name {
				return false
			}
		}
	}
	return true
}

// Metrics is what msb measures of one running VM, as watch shows it. msb takes part of it from
// the VM (the memory the guest says is available), so it is for display only, and no figure
// passes its own limit.
type Metrics struct {
	// CPU is how many of the host's CPUs the VM keeps busy; CPUs, how many it has.
	CPU  float64
	CPUs int
	// MemoryUsed is the VM's memory less what the guest reports as available, or what msb
	// counts itself when the guest has not reported. MemoryLimit zero means unknown.
	MemoryUsed, MemoryLimit uint64
	// DiskUsed and DiskSize are the root disk's; DiskSize zero means msb did not report it.
	DiskUsed, DiskSize uint64
	Uptime             time.Duration
}

// Metrics is msb metrics: the running VMs' live figures by name. Only the fields of Metrics are
// read; the rest of msb's answer is dropped.
func (r Runner) Metrics(ctx context.Context) (map[string]Metrics, error) {
	out, err := r.Output(ctx, Call{Args: []string{"metrics", "--format", "json"}, Timeout: 30 * time.Second})
	if err != nil {
		return nil, err
	}
	var listed []struct {
		Name      string   `json:"name"`
		CPU       float64  `json:"cpu_percent"`
		CPUs      int      `json:"cpus"`
		Memory    uint64   `json:"memory_bytes"`
		Available *uint64  `json:"memory_available_bytes"`
		Limit     uint64   `json:"memory_limit_bytes"`
		DiskUsed  *uint64  `json:"upper_used_bytes"`
		DiskFree  *uint64  `json:"upper_free_bytes"`
		Uptime    *float64 `json:"uptime_secs"`
	}
	if err := json.Unmarshal(out, &listed); err != nil || listed == nil {
		return nil, fmt.Errorf("%w: msb metrics", ErrInventory)
	}
	metrics := map[string]Metrics{}
	for _, l := range listed {
		if l.Name == "" {
			continue
		}
		m := Metrics{CPUs: min(max(l.CPUs, 0), 4096), MemoryLimit: l.Limit, MemoryUsed: min(l.Memory, l.Limit)}
		// NaN and negatives fail the first test; a VM cannot keep more CPUs busy than it has
		// by much (the runtime's own work counts), so twice is the cap.
		if l.CPU > 0 && m.CPUs > 0 {
			m.CPU = min(l.CPU/100, float64(2*m.CPUs))
		}
		if l.Available != nil && *l.Available <= l.Limit {
			m.MemoryUsed = l.Limit - *l.Available
		}
		if l.DiskUsed != nil && l.DiskFree != nil && *l.DiskUsed <= 1<<50 && *l.DiskFree <= 1<<50 {
			m.DiskUsed, m.DiskSize = *l.DiskUsed, *l.DiskUsed+*l.DiskFree
		}
		if l.Uptime != nil && *l.Uptime > 0 && *l.Uptime < 1e9 {
			m.Uptime = time.Duration(*l.Uptime * float64(time.Second))
		}
		metrics[l.Name] = m
	}
	return metrics, nil
}
