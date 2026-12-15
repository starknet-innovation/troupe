//go:build dev

package cli

import (
	"github.com/starknet-innovation/troupe/internal/harvest"
)

// The dev build is troupe with a maintainer's commands: built from the checkout with -tags
// dev, never released.

// devEntries are the maintainer commands.
var devEntries = []entry{
	{"agents", "list the agents and show their kits and seeds", agents, false},
	{"budget", "check this machine has room for a new VM", budgetCommand, false},
	{"harvest", "collect an agent's own skill edits before they are replaced (read only)", harvestCommand, false},
	{"kit", "check a kit's source folder and print the label its image must carry", kitCommand, false},
	{"reseed", "make an agent's skills, scripts or SOUL.md match the seeds", reseedCommand, false},
}

const devBuild = true

func harvestCommand(e env, args []string) int {
	return harvest.Run(e.ctx, e.out, e.err, args)
}
