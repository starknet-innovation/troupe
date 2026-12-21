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
	}
	if err := json.Unmarshal(out, &listed); err != nil || listed == nil {
		return nil, ErrInventory
	}
	records := map[string]Record{}
	for _, l := range listed {
		if _, taken := records[l.Name]; taken || l.Name == "" || l.CreatedAt == "" {
			return nil, fmt.Errorf("%w: msb lists a VM twice or without a name", ErrInventory)
		}
		record := Record{Name: l.Name, ID: l.CreatedAt, Status: "stopped"}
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
