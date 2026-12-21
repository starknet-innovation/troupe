//go:build dev

package cli

import (
	"fmt"

	"github.com/starknet-innovation/troupe/internal/help"
	"github.com/starknet-innovation/troupe/internal/registry"
)

var agentsHelp = help.Render(help.Command{
	Summary: "Print an agent's Slack app manifest, or write its composed seed home.",
	Usage:   []string{"agents slack-manifest AGENT", "agents materialize AGENT DIR"},
	Commands: []help.Row{
		{Name: "slack-manifest AGENT", Desc: "The kit's Slack app manifest named after the agent."},
		{Name: "materialize AGENT DIR", Desc: "Write the agent's composed seed home (~/.hermes) into DIR."},
	},
	Args: []help.Arg{
		{Name: "AGENT", Desc: "An agent troupe created."},
		{Name: "DIR", Desc: "The folder to write into."},
	},
})

func agents(e env, args []string) int {
	if helpRequested(args) {
		fmt.Fprint(e.out, agentsHelp)
		return 0
	}
	if len(args) == 0 {
		return usageError(e, agentsHelp, "agents needs a subcommand")
	}
	action := args[0]
	if action == "list" || action == "show" {
		return usageError(e, agentsHelp, "agents %s is now troupe %s", action, action)
	}
	rest, code, ok := subcommand(e, "agents "+action, agentsHelp, args[1:], nil)
	if !ok {
		return code
	}
	reg := e.registry()
	switch {
	case action == "slack-manifest" && len(rest) == 1:
		manifest, err := slackManifestFor(reg, rest[0])
		if err != nil {
			return fail(e, err)
		}
		fmt.Fprintf(e.out, "%s\n", manifest)
		return 0
	case action == "materialize" && len(rest) == 2:
		if err := reg.Materialize(rest[0], rest[1]); err != nil {
			return fail(e, err)
		}
		return 0
	}
	return usageError(e, agentsHelp, "agents %s: wrong arguments", action)
}

// slackManifestFor is the agent's Slack app manifest, named as people see it.
func slackManifestFor(reg registry.Registry, name string) ([]byte, error) {
	base, err := reg.Base(name)
	if err != nil {
		return nil, err
	}
	return registry.SlackManifestIn(base, displayName(reg, name))
}
