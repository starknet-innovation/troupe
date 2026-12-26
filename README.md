# troupe

Manage a troupe of Hermes agents, each in its own microVM, run by
[microsandbox](https://github.com/superradcompany/microsandbox) (`msb`).

**In development.** Run `troupe --help` for the commands. Building troupe itself and
maintaining agent kits: [docs/development.md](docs/development.md).

## Install

On Linux (x86_64, with KVM and glibc 2.28 or newer), with Docker installed, one command installs
the latest release:

```bash
curl -fsSL https://github.com/starknet-innovation/troupe/releases/latest/download/install.sh | sh
```

A troupe you built ([Build](#build)) installs the same way, from a checkout:

```bash
TROUPE_BINARY=/path/to/troupe sh install.sh
```

Run it as the user who will own the agents, not root. The installer puts troupe in
`~/.local/bin`, runs `troupe doctor`, has troupe download its microsandbox, and installs troupe's one systemd unit,
`hermes-vm@.service` (each agent's VM), asking for sudo only when it is missing or changed. It
also removes the unit of earlier versions, `hermes-gateway@.service`, and no other. A machine
that fails the doctor, or any failure or interruption, leaves the troupe binary that was there
before. A downloaded release is checked against the release's `SHA256SUMS`, which
catches a corrupted download; it comes from the same place as the binary.

**The microsandbox troupe brings.** troupe downloads the one version of `msb` it was made for to
`~/.local/share/troupe/msb`, checked against checksums inside troupe: the installer has it do so, and a
troupe you built does it when it first needs it. It is a build of
[our fork](https://github.com/barretodavid/microsandbox), with a patch that lets a VM reach hosts
without `msb` inspecting their TLS ([upstream's issue](https://github.com/superradcompany/microsandbox/issues/2349),
[why troupe needs it](#security-model)), under microsandbox's own license (Apache 2.0). A microsandbox
you installed yourself is neither used nor touched.

To update troupe later, run `troupe update`: it runs the latest release's own installer, as above, and
does nothing when troupe is already the latest. It asks for sudo first. Running agents keep
running; a changed unit, or a new `msb`, applies from each agent's next start. `troupe doctor` says
when a newer release is out. `troupe update` replaces the installed troupe (`~/.local/bin/troupe`),
so it refuses when run from anywhere else.

`troupe doctor` checks this machine, one line per requirement; `create` runs the same checks
first and refuses on any failure or requested action (a note, such as an older systemd, never
stops it):

| Kind | Requirement | If missing |
|---|---|---|
| Hardware | an x86_64 CPU | fails |
| Hardware | KVM (`/dev/kvm`) usable by you | fails |
| Keys | how keys will be kept, strongest available ([key protection](#key-protection)) | noted below a TPM; `create` asks |
| Software | systemd (one older than 259, the version troupe is tested on, is noted) | asks for your action |
| Software | Docker with buildx | asks for your action |
| Software | `msb`: its version, or that troupe will download it. Whether it inspects TLS only for the hosts a key is for cannot be told without a VM: `create` checks it in the new VM | asks for your action only if it does not run |
| Software | sudo | asks for your action |
| Software | troupe's systemd unit installed and current | asks for your action (run the installer again); an earlier version's unit still there is noted |
| Software | troupe itself, against its latest release (a build from a checkout is not checked) | noted when a newer one is out (`troupe update`) |

## Creating an agent from a published kit

```bash
troupe create hermes --name jane
```

creates a new agent from the latest published kit of an agent type, with no kits checkout.
troupe knows no type itself: TYPE is the name of any kit the registry holds (`hermes`, `coder`, `bouncer` and `concierge` in the default one), so a newly published kit is a new type with no troupe release. `troupe create TYPE --help` shows that type's sizes and what it asks for, read from the registry without pulling the kit. Room for the agent is checked here, against its kit's sizes, before any key is asked.
troupe pulls `REGISTRY/TYPE:latest` (the `registry` machine setting) and pins the version it
names: the agent is built from `REGISTRY/TYPE:VERSION`, whose tag never moves, never from
`latest`, so a later version changes it only when you run `troupe upgrade`. It reads the kit's label
([the kit's label](#the-kits-label): the services the type needs, its settings and its default
sizes) from the image it pinned, and keeps that with the kit's `/usr/share/troupe/` files (its
default SOUL, its tools and a copy of its seeds) in troupe's data folder,
asks for each service's key in the kit's order, after the kit's line on what the key is and
where to get it (hidden; Enter skips an optional one; every question troupe asks is in bold cyan on a
terminal, so it is plain that it waits for you, and plain text with `NO_COLOR` set), and stores
it as strongly as the machine allows ([key protection](#key-protection)), and writes the agent's
record and seeds to `~/.local/share/troupe/agents/NAME/` (`agent.json`). Then it builds the
VM's image with Docker (the pinned kit with the agent's seeds laid over the kit's), hands it to
`msb`, removes Docker's image of it (Docker's build cache keeps its layers, the seeds' included,
until you prune it), creates the VM with each key declared for its hosts, lets the
host unit start it, sets up Slack and the kit inside, and starts the gateway.
`--cpu`, `--memory`, `--storage` (the root disk) and `--docker` (the Docker disk, for images and
build cache) change the kit's default sizes. Each takes a number or `max`: all this machine can
give, after the reserves the budget keeps (2 GiB of memory for the host,
1.25 GiB for the VM's own overhead, 10% of the disk free) and every other running VM of troupe's. On a
host for one agent, `--cpu max --memory max --storage max --docker max` gives it everything; with
both disks at `max`, the free disk is split in the kit's ratio of root to Docker disk. A `max` that
leaves a disk under 10 GiB, or less than 1 CPU or 1 GiB, is refused. `--soul FILE` replaces its
default SOUL. `create` then runs a self-test: one message through the agent's own Hermes
and model provider, judged on transport only (the configured model completed a turn), with the
reply shown. A failure names the likely cause (the key, the network, the provider); the agent
stays created. For a kit that uses WhatsApp, it goes straight on to linking it.

**Names.** `--name` is the name people read, kept as typed ("Mr. Doyle"): troupe uses it in the
agent's SOUL, its Slack app and its progress lines, and records it in `agent.json`. Every
command takes the ID troupe derives from it: lowercase ASCII letters and digits, accents folded,
every other run of characters one hyphen ("Mr. Doyle" is `mr-doyle`). A name holds at most 35
characters, Slack's limit for an app.

**Slack.** A type whose kit ships a Slack app manifest (`coder`) sets Slack up at `create`: troupe
prints a link that opens Slack's create-from-manifest flow pre-filled with the whole manifest
(the whole address, alone on its line so it copies cleanly; no file is written), then asks for the
app-level and bot tokens (hidden), each after the kit's `help` on where to find it, and the member ID of the agent's manager (usually yours). The manager starts as the only person the
agent talks to, and once they DM it, its notices go to that DM (the bot cannot open a DM
itself). From then on the manager runs it from
Slack: they admit other people (who may give it work, not change its configuration), point it
at channels, and hand it over to a new manager by telling it so, with no command on this
machine. troupe checks only the shape of these live settings: a manager on an allowlist of
member IDs, and a home that is never a boundary channel. A `reset` starts the agent from what
`create` was given, so the manager then tells it again; `upgrade` keeps them. The Slack tokens
are keys like any other: the gateway reads `SLACK_APP_TOKEN` and `SLACK_BOT_TOKEN` from its
environment, where each holds a placeholder. The agent's `.env` names the bot token's
placeholder too, never the token, since `hermes send` run by the agent reads it there. The host
makes no call to Slack: the checks of the app, the workspace and the boundary run as a job in
the VM, with those placeholders. The agent keeps its own `slack.env` in its folder, holding the
workspace its bot token belongs to, learned and pinned at its first Slack setup. A `create` or
`reset` also checks this machine's boundary channels, if set (`troupe config set
slack-boundary-public C…` and `slack-boundary-private`), which the agent must be unable to read
or post in; unset, no boundary is checked. A kit's `env` file starts the agent's `.env`.

**WhatsApp.** A type whose kit carries the steps to link WhatsApp (`tools/whatsapp-link.py`, such as
`concierge`) runs them at the end of `create`, on your terminal: the kit says what to do on the phone
and shows the QR code. Stopped with Ctrl+C or by closing the terminal, they leave an agent that works
and is on no WhatsApp yet. `troupe whatsapp link ID` runs them again: then, when WhatsApp drops the link, after a
`reset` (which erases it), or to change the agent's admin. `upgrade` and `rebuild` keep the link.

**Kit settings.** A kit may also declare settings in its label: values that are not keys,
which `create` asks for before the keys, shown as typed, each after the kit's line on what it is.
Every one is optional (Enter leaves it empty), and an answer must have the form the kit declares.
Each answer becomes one line of the agent's `.env`, after the Slack lines. Like the Slack
settings, a `reset` starts the agent from what `create` was given, `upgrade` keeps
what the agent holds then, and a setting a newer kit version adds is never asked by `upgrade`:
the kit decides what an agent without it does.

**Optional keys.** Only the services an agent was given keys for are recorded (in
`agent.json`) and declared to its VM; `troupe secret set ID SERVICE` adds one the kit declares, later.

**`--avatar PATH|URL`** gives the agent a profile picture: a file, or an `https` address fetched
once (no plain http, even by redirect), a PNG or JPEG of at most 5 MiB, checked by its first
bytes and never decoded on the host. It becomes the agent's seed `assets/profile-picture.png`
(or `.jpg`), its SOUL says where it is so the agent can look at it. A manifest cannot carry the Slack app's
icon, so after the Slack tokens `create` says where to upload the same picture by hand (download it first if you gave an
address); nothing is copied to your folder.

Day to day:

| Command | What it does |
|---|---|
| `troupe list [--json]` | Lists this machine's agents: whether each is running, its kit and version, its sizes and when it was created. An agent whose record or kit troupe cannot read is listed as `damaged`, with the reason. It reads troupe's records, `msb`'s list of VMs and systemd; nothing runs in a VM. |
| `troupe show NAME [--json]` | Shows one agent: the same, plus the Hermes version its kit ships, the services it has keys for, the kit's services it has none for, and its folders. |
| `troupe watch [--interval SECONDS]` | Shows the agents live on a full screen, one row each: its kit, its state, and its CPU, memory and disk use, with this machine's own below them. Up and down scroll when the rows do not fit, and `q` quits. It only shows: nothing in it changes an agent and nothing runs in a VM. A Docker disk's figure is marked `~`: it is what the disk's file takes on this machine, which is about the most the disk has held, since the file keeps its size when Docker deletes something. It needs a terminal (over SSH, `ssh -t HOST troupe watch`); `troupe list` and `troupe show` print once. |
| `troupe chat NAME` | Talks to a running agent from this terminal: Hermes's own chat in its VM, with the profile its kit names (Hermes's default one unless it names another). It works with or without Slack. |
| `troupe whatsapp link NAME` | Links a running agent to WhatsApp on this terminal, or links it again, for a kit that uses it. |
| `troupe start NAME`, `troupe stop NAME` | Starts the agent's VM and keeps it starting at boot; lets the agent finish its work, then stops its VM and keeps it stopped. |
| `troupe restart NAME` | Restarts the gateway inside the VM once the agent's work is done, and waits until it is back. The VM keeps running. |
| `troupe reset NAME [--check]` | Factory reset after you confirm: the agent starts fresh from the kit version it is pinned to (the one it was created from, or upgraded to), keeping itself and its keys. `--check` only proves a reset would pass its preflight. |
| `troupe delete NAME` | Removes the agent after you type its name as shown ("Mr. Doyle", not `mr-doyle`): its VM and the VM's image, its keys, receipts, recovery backups, logs and the folder troupe wrote for it. The name is then free. It reminds you to revoke its keys at their providers and delete its Slack app. |
| `troupe upgrade NAME` | Moves the agent into a new VM on the newest version of its kit (same MAJOR), keeping Hermes's state (memory, sessions, skills, settings) and `/home/agent/workspace` only, then makes its seeded skills and scripts match that version; each edit of the agent's own that a seed replaces is kept in `~/.local/state/live-apply/NAME/`, so harvest its lessons into the kit before publishing that version. An agent already on the newest version is left as it is. Asks for any key the new version requires, and refuses a changed Slack app manifest or a new MAJOR (create the agent again then). |
| `troupe rebuild NAME` | Moves the agent into a new VM on the kit version it already has, keeping the same as `upgrade`. For a VM that is damaged but still boots. It finishes an upgrade that stopped partway too. |
| `troupe resize NAME [--cpu N\|max] [--memory GiB\|max] [--storage GiB\|max]` | Changes the agent's CPUs, memory or root disk in place: the same VM, with both disks and everything on them. `max` is as for `create`, with the agent's own VM not counted against it. The root disk can only grow. The Docker disk keeps the size it was created with: `msb` cannot resize it. |

`reset` and `delete` ask you to confirm, then for sudo before any work; `chat` and `whatsapp link` need no sudo.

### The resource budget

`create`, `start`, `resize`, `reset`, `upgrade` and `rebuild` first compare what the agent
needs with what the machine has, counting every VM of troupe's:

| Resource | Counted | Available |
|---|---|---|
| Memory | every running VM's declared memory, plus 1.25 GiB each for the VM's own overhead | the machine's memory, minus a 2 GiB reserve |
| CPUs | every running VM's vCPUs | the machine's CPU threads (`nproc`) and half again: VMs idle between bursts, so shared CPUs only slow a burst down (memory is never overcommitted) |
| Disk | what every VM disk may still grow (they are sparse), plus a new agent's disks | the free space on their filesystem, minus 10% of it |

A VM unit that is up counts as running, since it boots its VM again within seconds. Over
budget, troupe shows by how much and asks you to confirm; `--force` confirms, for scripts, and
`reset --check` reports it as a failure without asking. It refuses what cannot work at all:
one agent wanting more memory or CPUs than the machine has, and a running VM whose size `msb`
does not report. A host figure it cannot read (memory, the disks' filesystem) is noted and not
checked.

Public kits need no token: troupe checks that by reading the kit's manifest with an empty
Docker configuration. A private registry needs one token that can read the kits (on GitHub, a
classic token with `read:packages`): troupe reads the kit through Docker only, so the first
`create` asks for the token once and logs Docker in with it, on stdin. When the registry says it
holds no such kit, which GitHub's does for a login that may read there, `create` says so ("the
registry holds no REGISTRY/TYPE kit: check the type's name"). To anyone else GitHub's answers
alike for a kit it does not hold and one a login may not read, so a mistyped type looks refused too: when
Docker already holds a login the registry accepts, `create` stops there ("no REGISTRY/TYPE kit,
or this machine's Docker login cannot read it") and never asks for a token, so a working login
is never replaced; when that login is real but may not read the kits, run `docker logout HOST`
and create again to be asked for one that can. With no such login, `create` cannot tell the two
apart and asks for a token, saying first that the kit may not exist.

### The kit's label

A kit tells troupe what `create` asks for and allocates in one image label,
`org.host.troupe.kit`: a JSON document with a `format` number (2), the default sizes
(`defaults`), the settings (`settings`) and the services (`services`). A service is one key:
its `name`, the `prompt` and `help` shown when it is asked, whether it is `required`, whether
it is one of the two Slack tokens (`slack`), the variable the agent reads it from (`env`: not one
the system, `msb` or Hermes reads, such as `PATH`, `TMPDIR` or `SSL_CERT_FILE`) and
the hosts it may be sent to (`hosts`). troupe owns that format, and its dev
build's `troupe kit label DIR` is the label's only producer and a kit's check before it is
published ([development](docs/development.md)). Reading is tolerant and publishing is strict:
`create` skips a field it does not know, so a kit may add one without locking out installed
troupes, while `troupe kit label` refuses one. `format` grows only for a change an older troupe
must not ignore: a kit in a newer format is refused with "run `troupe update`", and a kit in
format 1 (made for Docker Sandbox) or with no label is refused as too old, for `create` and as
the target of an `upgrade`.

## Resetting, upgrading and resizing

`troupe reset NAME` lets the agent finish its current work, deletes its VM and creates a fresh
one from its kit and seeds, with its keys declared again, sets up Slack and its kit, and starts it.
`troupe upgrade NAME` moves the agent into a new VM from the newer kit and keeps its state: a
quiesced Hermes backup and a workspace archive of the old VM, its removal (authorized only by
that backup), the new VM, the state and workspace restored, the kit's own part of the move if it has one, then one model turn through the
moved agent proves it works; nothing asks you after sudo and the keys. Only Hermes's state and
`/home/agent/workspace` move (with the files of the containers that Hermes profiles work in, whole): the Docker disk (images, volumes, build cache) and everything else
on the root disk (packages installed there, files outside the workspace) start empty. The
quiesced backup stays with the receipts as the restore point. `troupe rebuild NAME` is the same
move onto the version the agent already has. Each step of these leaves a receipt, so an
interrupted run resumes when run again. Once a move has the backup and begins to remove the old
VM, the backup is the agent's state: `troupe start` refuses until the move is finished. Before any downtime, a move checks the host can hold both
archives above a 50 GiB reserve, counting what the root filesystem actually holds (as the VM
reports it, plus a tenth) rather than its declared size; each archive is still capped while it
streams, whatever the VM said.

`troupe resize NAME` moves nothing: it lets the agent finish its work, stops its VM, changes the
VM's sizes with `msb modify`, starts it again and checks the sizes from inside. Interrupted or
failed at any point, it starts an agent that was running again; so does `secret set`.

The commands that act on an agent refuse to run with `TROUPE_MSB_HOME` set: its unit runs its VM
from `~/.troupe/msb`.

`troupe reset NAME --check` proves the reset's preflight would pass (the keys, the unit, the
machine's budget and the kit) and changes nothing but the host's build cache: no
prompt, no sudo, no exec into the VM. `--yes` answers reset's question, for scripts; `--force`,
as in every command, only confirms an agent over the machine's budget.

## Secrets

`troupe secret set AGENT SERVICE` asks for a key without showing it and stores it at the
agent's [key protection](#key-protection). A VM takes its keys when it starts, so `set` then
lets a running agent finish its work and starts its VM again (the same VM, with everything on
it); a service the VM does not have yet is declared to it first (`msb modify NAME --secret
VARIABLE:passthrough=*@HOSTS`). An upgrade, rebuild or reset that stopped on a bad key is
finished by rotating that key and running the command again. `troupe secret check AGENT` proves
every key stored and readable, and declared to the VM for exactly the hosts its kit names,
without showing one. An agent's services are those its kit's label declares.

### Key protection

Keys live under `~/.local/state/credentials/NAME/`, in private folders. `create` keeps each new
agent's keys the strongest way the machine offers, records it in that folder's `tier` file, and
keeps it for the agent's life:

| Tier | When | Key file | Read at a VM's start with | A copy of the disk |
|---|---|---|---|---|
| TPM | `has-tpm2` reports full support (`systemd-analyze`, or `systemd-creds` on 256), systemd 256+ | `SERVICE.cred`, sealed by the TPM and the host key | `systemd-creds --user decrypt` | cannot read it |
| Host key | `systemd-creds` without a usable TPM, systemd 256+ | `SERVICE.cred`, encrypted with the root-only host key | `systemd-creds --user decrypt` | can read it (the host key is on it) |
| File | neither | `SERVICE.key`, plain, read only by you (`0400`) | a plain read | can read it |

Below the TPM, `create` says what the keys will get and asks, before sudo or any other setup;
anything but yes, or no terminal to ask on, stops it with nothing done. No flag skips that
question. Each tier accepts only its own file format, so a weaker file never stands in for a
stronger agent's key. In every tier, anything running as your user, or as root, can read the
keys: the TPM protects against a copied disk, not against this machine's own accounts.

A key is read only when the agent's VM starts, and from then on lives in that VM's host
process. A key you rotate with `troupe secret set` is in use once that command has finished:
revoke the old one at the provider then. A leaked key is revoked at the provider at once, and
the agent's requests fail until it has the new one.

## Security model

Each agent fully controls its own VM, so everything that comes out of one is untrusted:
answers, files, logs, names. troupe holds these lines:

- A compromised agent cannot harm the host, other agents or the operator's data. A
  compromised agent breaking only its own `reset` or `resize` is accepted: it can already
  break itself.
- The host never parses VM data beyond small JSON answers, each capped at 1 MiB (16 MiB for the
  two that carry the agent's skill files: an upgrade's last step and the dev build's harvest).
  Archives from a VM are only hashed and stored on the host. They
  are checked and unpacked inside a VM, with the same parser the restore uses.
- Every stream from a VM is size-capped and never writes into a free-space reserve. Every
  wait has a deadline, except for you: a prompt (sudo's included), `troupe chat` and `troupe whatsapp link` last until
  you end them.
- `msb exec` boots a stopped VM, so troupe asks `msb` first and runs nothing in a VM that is not
  running. Every `msb` call gets a short list of variables, never the environment troupe was
  run with: a key exported in your shell cannot reach a VM.
- VM text reaches a terminal or a log only escaped. Secrets travel only on stdin, or in the
  environment of the one host tool that uses them, never in arguments, logs or output.
- `troupe chat` and `troupe whatsapp link` (also as the last step of `create`) are the exceptions to
  escaping: they are the operator's own session with the agent, like `msb exec --tty`, so their bytes
  reach the terminal raw. They run only for an agent that is already running.
- **Keys never enter the VM.** `msb` takes each key from the environment of the one command
  that starts the VM (`troupe vm start`, which decrypts them for that command only) and keeps
  it in the VM's host process, which runs as the host user, for as long as the VM runs. The
  VM sees a placeholder in the key's variable. When a request from the VM to one of the hosts
  the kit declared for that key carries the placeholder in a header, `msb` puts the key in its
  place on the way out; to any other host the placeholder goes as it is, never the key
  (`passthrough=*`: `msb` would otherwise refuse a request that carries one key's placeholder to
  another key's host). A placeholder in a URL is not replaced.
- **TLS is inspected only where a key goes.** `msb` decrypts HTTPS only to the hosts a key is
  declared for, with a certificate authority of its own that the VM trusts. Every other host's
  TLS passes untouched, checked by the name in its handshake only, so containers and builds in
  the VM need no extra certificate. `create`, `reset`, `upgrade` and `rebuild` check, from inside
  the new VM, which certificate `ghcr.io` presents, and refuse an `msb` that inspects every host.
  The check is skipped for an agent with a key for `ghcr.io` itself, and no other command makes it.
- **Network.** Only DNS and HTTPS (port 443) to public addresses leave the VM.
- **Keys on the host.** At each start `msb` also writes the keys to a temporary file it has
  already unlinked; troupe points that at `/dev/shm`, so it is in memory. It, like the VM's own
  process, reaches a disk only where the machine swaps: encrypt the swap, or have none. They are in no file under `msb`'s state, in no argument and in no log.
- A published kit is the publisher's, trusted because the operator chose the
  registry: troupe lists no types of its own, so the `registry` setting is the one gate on what
  `create` can make, and whoever can push to it decides what an agent's keys reach. Its files
  still reach the host only as a size-capped stream of plain files and folders, none outside
  troupe's folder for that kit, and its label only as a size-capped JSON document, decoded into
  typed values with counted lists and checked whole before any file is copied out. A type's
  name is one path component of lowercase letters, digits and hyphens. What `create TYPE
  --help` reads from the registry is shown and never acted on: `create` reads the label again
  from the image it pinned and pulled. An agent is pinned to the version it was created from
  until you run `troupe upgrade`.

## The host unit and the guest unit

Each agent has one unit on the host and one in its VM:

- **`hermes-vm@NAME.service`, on the host, owns the VM.** It starts it (`troupe vm start`:
  read the keys, `msb start`) and stops it (`troupe vm stop`: stop the gateway in the VM, then
  shut the VM down), and starts it again at boot or when it dies. The VM is one process of that
  unit: there is no daemon. `msb`'s state (the VMs' disks and images) lives in `~/.troupe/msb`, a
  private folder of troupe's own, apart from any `msb` you use yourself.
- **`hermes-gateway.service`, in the VM, owns the gateway.** The kit's image runs systemd and
  ships this unit; troupe enables, starts, stops and restarts it through the VM's systemd, and
  reads from it whether the gateway runs. `troupe restart` restarts only this unit.

## Build

troupe is one static binary with no runtime dependencies. Building needs Go 1.26 or newer:

```bash
CGO_ENABLED=0 go build -o ~/.local/bin/troupe ./cmd/troupe
```

## Where troupe keeps things

An agent's record and seeds live in troupe's data folder (`$XDG_DATA_HOME/troupe`, else
`~/.local/share/troupe`): `agents/NAME/` (`agent.json`: its kit, pinned by version, its sizes
and its services); troupe keeps that kit's files in `kits/TYPE-VERSION/`. Machine settings (`timezone`,
`collector-timer`, `registry`, `slack-boundary-public`, `slack-boundary-private`) live in
`~/.config/troupe/config.json`; change them with `troupe config`. Keys are kept under
`~/.local/state/credentials/NAME/` ([key protection](#key-protection)), and the VMs under
`~/.troupe/msb`.

## Host and guest

On the host troupe needs only Linux with systemd and sudo (to drive the agents' units),
ideally `systemd-creds` with a TPM for keys ([key protection](#key-protection)), and the docker
CLI with buildx to pull a kit and build an agent's VM image; it never runs Python there. Inside
each VM it installs its guest jobs (`guest/`) and runs them on Hermes's own Python, because they
call Hermes's functions.
