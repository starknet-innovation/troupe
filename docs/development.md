# Developing troupe and agent kits

troupe has two builds from one source tree:

- **The release** (`go build`): the end-user commands in the [README](../README.md), and nothing
  else.
- **The dev build** (`go build -tags dev`): the same `troupe` with a maintainer's commands. It
  is built from the checkout and never released; `troupe version` ends with "(dev build)".

```bash
CGO_ENABLED=0 go build -tags dev -o ~/.local/bin/troupe ./cmd/troupe
```

Files that only the dev build compiles start with `//go:build dev`; the in-VM jobs only it ships
are listed in `embed_dev.go` (the rest in `embed.go`).

## Maintainer commands

| Command | What it does |
|---|---|
| `troupe agents materialize\|slack-manifest` | Writes an agent's composed seed home, prints its Slack app manifest. |
| `troupe reseed skills\|scripts\|soul AGENT` | Puts seed changes into a running agent without a reset. Your seeds win: it overwrites the agent's own edits to those files and keeps each overwritten copy in its receipt. Needs a finished reset or create. |
| `troupe kit label DIR` | Checks a kit's source folder as `create` would and prints its label: the one line of JSON its published image must carry as `org.host.troupe.kit` ([the kit's label](../README.md#the-kits-label)). It reads `DIR/troupe/` (`defaults.json`, `services.json` and, for a kit with settings, `settings.json`), `DIR/templates/env` and `DIR/slack-app-manifest.json`; a kit `create` would refuse, or a field troupe does not know, exits 1 and prints nothing. The publisher runs it before every build and passes the output to the build (`docker buildx build --label org.host.troupe.kit=…`). |
| `troupe harvest AGENT` | Read only collection of the agent's own skill edits, before a reset, reseed or upgrade replaces them; it prints where they are and the next step (blend them into the kit by hand or with an LLM, then reseed or upgrade); an agent's seeds are its pinned kit's. |
| `troupe budget check --name NAME --cpu N --memory GiB --disk GiB [--count N]` | Whether this machine has room for a new VM (or `--count` of them at once), counted as `create` counts a new agent: exit 0 when it fits, 3 when over budget (with the figures; the caller decides), 1 when it can never fit or the check could not run. Never asks; other tools (such as a Lab's) call it before creating a VM of their own. |

`troupe watch` also shows, in the dev build, what a maintainer follows: the VMs that are no agents
(the Labs), temperatures, failed systemd units, a newer microsandbox upstream, and the published
kits against the newest Hermes. troupe itself names no kit, so tell it which ones to follow:

```bash
troupe config set watch-kits helper,writer
```

It asks the registry (through your Docker login) and GitHub, beside the screen; nothing runs in a VM.

## A kit's source folder

`troupe kit label DIR` reads a kit's source folder; [`examples/kit`](../examples/kit) is one:

```bash
troupe kit label examples/kit
```

- `troupe/defaults.json`: the default sizes (`cpus`, `memory_gib`, `root_gib`, `docker_gib`)
  and, optional, `chat_profile`: the Hermes profile `troupe chat` opens instead of the default one.
- `troupe/services.json`: the keys an agent of the type takes, in prompt order. Each service
  has a `name`, the `prompt` and `help` `create` shows, `required`, `slack` (true for the two
  Slack tokens), `env` (the variable the agent reads the key from, which holds a placeholder in
  the VM) and `hosts` (the only hosts the key is sent to).
- `troupe/settings.json`, optional: the settings `create` asks for before the keys.
- `templates/env`, optional: the start of the agent's `.env`; `slack-app-manifest.json`,
  optional: the Slack app `create` sets up.

The kit's image carries the label, the same files under `/usr/share/troupe/`, systemd as its
init and a `hermes-gateway.service` that runs the gateway as the agent's user. troupe builds
each agent's VM image from it by laying the agent's seeds over the kit's, and nothing else.

## A kit's own steps

A kit may add its own steps, which troupe runs inside the VM on Hermes's Python, the first three
with the agent's composed seeds beside them:

- `tools/seed-check.py validate|check`: the kit's seed rules, run in the current VM before any
  downtime when it is running (validate, which only catches honest mistakes: the old VM is the
  agent's) and in the new VM before the first start (check, the one that counts);
- `tools/setup.py run`: setup before the first start of a `create` or `reset`, such as scheduled jobs.
  `TROUPE_REQUEST` names a JSON file with the agent's ID (`agent`) and the owner's time zone
  (`timezone`, an IANA name, empty when this machine names none);
- `tools/moved.py run`: in an `upgrade` or `rebuild`, after the state is restored in the new VM and before
  the gateway starts, for what a backup does not carry (Hermes's leaves out links). A failure stops
  the move there, and the next run repeats it;
- `tools/whatsapp-link.py`: links the agent to WhatsApp on the operator's terminal, run from the
  image at the end of `create` and by `troupe whatsapp link`. It may stop the gateway while it works
  and starts it again; a nonzero exit means not linked, and troupe then starts the gateway itself
  (a closed terminal kills the tool in the VM outright).

The VM's image is built into the host's build cache while the old VM still runs, so one that
does not build stops a reset before anything is removed. A resumed reset enables the gateway again
before starting it, so a `troupe stop` between attempts never leaves a finished agent off at
boot.

## The microsandbox troupe runs on

`internal/msb/pin.go` pins it: the version, and the address and checksum of each file. To adopt
another, publish its build on [the fork](https://github.com/barretodavid/microsandbox) first (its
`FORK.md` says how; it changes nothing for anybody yet), change the whole pin here, and build troupe:
your own machine then runs it, so it is tested before a troupe release brings it to others.
`TROUPE_MSB=PATH` with [the live test](#the-live-test) tries a build that is not published.

## Releasing

The recipe (first release: v0.1.0):

```bash
git tag vX.Y.Z
CGO_ENABLED=0 go build -trimpath -o troupe-linux-amd64 ./cmd/troupe   # the release: no -tags dev
sha256sum troupe-linux-amd64 > SHA256SUMS
```

then a GitHub release for the tag with three files: `install.sh` (the tag's own),
`troupe-linux-amd64` and `SHA256SUMS`. The documented install command takes all of them from
`releases/latest/download`, so an installer never meets another release's troupe. Before publishing,
run the installer on those very files on a clean machine or container
(`TROUPE_RELEASE=file:///path/to/them sh install.sh`). Never replace a published file, and publish
troupe before a kit that needs it.

A binary built at a clean tag says `troupe X.Y.Z`; one built
anywhere else says its commit. Build it from a plain clone at the tag (`git clone --branch vX.Y.Z`),
not a `git worktree`: there Go records no version, and the binary says `troupe unknown`.

`troupe units render NAME` (hidden) prints a unit with this host's values; the installer and
a host's own upgrade tools can use it.

## Tests

Run both builds' tests; the dev build's cover the maintainer commands and the code they share
with the release.

```bash
go vet ./... && go test ./...
go vet -tags dev ./... && go test -tags dev ./...
python3 -m unittest discover -s guest/tests
```

## The live test

`internal/msb` is every `msb` call troupe makes; `internal/agent/vm.go` is an agent's VM (its
image, `msb create`, the host unit, the gateway's unit in the VM).

One test takes a real throwaway agent through its whole life with the commands' own code:
create, restart, `secret set` (a rotated key, then a service the VM did not have), resize, stop
and start, reset (once interrupted while `msb` creates the VM), rebuild (once interrupted after
the old VM is gone, and stopped before the model turn that would prove it) and delete. It spends no inference (no message is sent to the agent) and uses no real key
(it stores random strings), and runs only when asked:

```bash
TROUPE_MSB_HOME=/some/short/scratch/folder TROUPE_MSB_LIVE=REGISTRY/TYPE:VERSION \
  go test ./internal/agent/ -run '^TestLive$' -count=1 -timeout 100m -v
```

`TROUPE_MSB_LIVE` names a kit image this machine's Docker holds. For one built here and not
pushed, which carries no label yet, add `TROUPE_MSB_LIVE_SOURCE=DIR`, the kit's source folder:
the test labels a copy of the image as `troupe kit label DIR` would. `TROUPE_MSB_HOME` is
required, and holds everything the test writes: microsandbox's state, and the home folder the
test runs with (troupe's data, state and keys). Keep its path short (`msb` refuses a home whose
socket paths pass 107 bytes) and on a real disk. The test needs no sudo: a script stands in for
`systemctl` and runs the unit's own `troupe vm start` and `troupe vm stop`, so the real unit
file and systemd's own restart of a dead VM are not covered by it.
