# troupe

Manage a troupe of Hermes agents, each in its own Docker Sandbox.

**In development.** Commands land one milestone at a time; today troupe offers `chat`,
`config`, `create`, `delete`, `doctor`, `guard`, `reset`, `resize`, `restart`, `secret`,
`start`, `stop` and `version`. Run `troupe --help` for the current list. Building troupe itself
and maintaining agent kits: [docs/development.md](docs/development.md).

## Install

On Linux (x86_64, with KVM), with Docker and Docker Sandboxes (`docker-sbx`) installed and sbx
signed in to Docker (`sbx login`), one command installs the latest release:

```bash
curl -fsSL https://raw.githubusercontent.com/starknet-innovation/troupe/main/install.sh | sh
```

A troupe you built ([Build](#build)) installs the same way, from a checkout:

```bash
TROUPE_BINARY=/path/to/troupe sh install.sh
```

Run it as the user who will own the agents, not root. The installer puts troupe in
`~/.local/bin`, runs `troupe doctor`, and installs troupe's two systemd units
(`sbx-daemon.service`, which runs the sandbox daemon, and `hermes-gateway@.service`, each agent's
gateway), asking for sudo only when they are missing or changed, or the daemon is not running
under its unit. It refuses while a sandbox daemon runs outside that unit (stop it with `sbx daemon
stop` first), and leaves the units out until sbx is installed and signed in to Docker (`sbx login`;
run it again then): signed out, sbx refuses every sandbox command, so the daemon could not start. Once the daemon
runs, it sets the machine's sandbox network policy to `balanced` when none is set (sbx creates no sandbox
without one); a policy already set is never replaced. A machine that
fails the doctor, or any failure or interruption, leaves the troupe binary that was there before;
units already written stay, and a later run finishes them. A downloaded release is checked against the release's `SHA256SUMS`, which
catches a corrupted download; it comes from the same place as the binary.

To update troupe later, run `troupe update`: it runs the latest release's own installer, as above, and
does nothing when troupe is already the latest. It asks for sudo first. Running agents keep
running; a changed gateway unit applies from each agent's next restart. `troupe doctor` says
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
| Software | sbx 0.48 or newer | asks for your action |
| Software | sbx signed in to Docker (read from sbx's sign-in store, without running sbx) | asks for your action (`sbx login`) |
| Software | sudo | asks for your action |
| Software | troupe's systemd units installed and current, running the sandbox daemon | asks for your action (run the installer again) |
| Software | troupe itself, against its latest release (a build from a checkout is not checked) | noted when a newer one is out (`troupe update`) |

## Creating an agent from a published kit

```bash
troupe create hermes --name jane
```

creates a new agent from the latest published kit of an agent type, with no kits checkout.
troupe knows no type itself: TYPE is the name of any kit the registry holds (`hermes`, `coder` and `bouncer` in the default one), so a newly published kit is a new type with no troupe release. `troupe create TYPE --help` shows that type's sizes and what it asks for, read from the registry without pulling the kit. Room for the agent is checked here, against its kit's sizes, before any key is asked.
First it makes sure sbx accepts kits from `REGISTRY/` (a fresh sbx allows only `docker.io/`): it adds
that prefix to sbx's `kit.allowedSources`, keeping every entry there, which admits no other kits on
the same host. troupe pulls `REGISTRY/TYPE:latest` (the `registry` machine setting) and pins the version it
names: the agent is composed from `REGISTRY/TYPE:VERSION`, whose tag never moves, never from
`latest`, so a later version changes it only when you run `troupe upgrade`. It reads the kit's label
([the kit's label](#the-kits-label): the services the type needs, its settings and its default
sizes) from the image it pinned, and keeps that with the kit's `/usr/share/troupe/` files (its
default SOUL, its tools and a copy of its seeds) in troupe's data folder,
asks for each service's key in the kit's order, after the kit's line on what the key is and
where to get it (hidden; Enter skips an optional one), and stores
it as strongly as the machine allows ([key protection](#key-protection)), writes the agent's environment to `~/.local/share/troupe/agents/NAME/`
(`sbxenv.yaml`, its mixin, `storage.env`, `source.json`), then runs the same create as below.
`--cpu`, `--memory`, `--storage` (the root disk) and `--docker` (the Docker disk, for images and
build cache) change the kit's default sizes. Each takes a number or `max`: all this machine can
give, after the reserves the budget keeps (2 GiB of memory and the sandbox daemon's for the host,
1.25 GiB for the VM's own overhead, 10% of the disk free) and every other running sandbox. On a
host for one agent, `--cpu max --memory max --storage max --docker max` gives it everything; with
both disks at `max`, the free disk is split in the kit's ratio of root to Docker disk. A `max` that
leaves a disk under 10 GiB, or less than 1 CPU or 1 GiB, is refused. `--soul FILE` replaces its
default SOUL. Every `create` ends with a self-test: one message through the agent's own Hermes
and model provider, judged on transport only (the configured model completed a turn), with the
reply shown. A failure names the likely cause (the key, the network, the provider); the agent
stays created.

**Names.** `--name` is the name people read, kept as typed ("Mr. Doyle"): troupe uses it in the
agent's SOUL, its Slack app and its progress lines, and records it in `source.json`. Every
command takes the ID troupe derives from it: lowercase ASCII letters and digits, accents folded,
every other run of characters one hyphen ("Mr. Doyle" is `mr-doyle`). A name holds at most 35
characters, Slack's limit for an app.

**Slack.** A type whose kit ships a Slack app manifest (`coder`) sets Slack up at `create`: troupe
prints a link that opens Slack's create-from-manifest flow pre-filled with the whole manifest
(the whole address, which every terminal shows; no file is written), with the steps after it, then asks for the app-level and bot tokens (hidden) and the
member ID of the agent's manager (usually yours). The manager starts as the only person the
agent talks to, and once they DM it, its notices go to that DM (the bot cannot open a DM
itself). From then on the manager runs it from
Slack: they admit other people (who may give it work, not change its configuration), point it
at channels, and hand it over to a new manager by telling it so, with no command on this
machine. troupe checks only the shape of these live settings: a manager on an allowlist of
member IDs, and a home that is never a boundary channel. A `reset` starts the agent from what
`create` was given, so the manager then tells it again; `resize` keeps them. The agent keeps its own `slack.env`
in its folder, holding the workspace its bot token belongs to, learned and pinned at its first
Slack setup. A `create` or `reset` also checks this machine's boundary channels, if set (`troupe config
set slack-boundary-public C…` and `slack-boundary-private`), which the agent must be unable to
read or post in; unset, no boundary is checked. A `resize` keeps the Slack app and tokens, so it
checks only the new VM's side and does not probe them again: run `troupe reset` to apply a boundary
set later. A kit's `env` file (`coder`'s) starts the agent's
`.env`.

**Kit settings.** A kit may also declare settings in its label: values that are not keys,
which `create` asks for before the keys, shown as typed, each after the kit's line on what it is.
Every one is optional (Enter leaves it empty), and an answer must have the form the kit declares.
Each answer becomes one line of the agent's `.env`, after the Slack lines. Like the Slack
settings, a `reset` starts the agent from what `create` was given, `resize` and `upgrade` keep
what the agent holds then, and a setting a newer kit version adds is never asked by `upgrade`:
the kit decides what an agent without it does.

**Optional keys.** Only the placeholder services an agent was given keys for are recorded (in
`source.json`) and wired; `troupe secret set ID SERVICE` records one the kit declares later.

**`--avatar PATH|URL`** gives the agent a profile picture: a file, or an `https` address fetched
once (no plain http, even by redirect), a PNG or JPEG of at most 5 MiB, checked by its first
bytes and never decoded on the host. It becomes the agent's seed `assets/profile-picture.png`
(or `.jpg`), its SOUL says where it is so the agent can look at it. A manifest cannot carry the Slack app's
icon, so the Slack steps say to upload the same picture by hand (download it first if you gave an
address); nothing is copied to your folder.

Day to day:

| Command | What it does |
|---|---|
| `troupe chat NAME` | Talks to a running agent from this terminal: Hermes's own chat in its VM. It works with or without Slack. |
| `troupe reset NAME [--check]` | Factory reset after you confirm: the agent starts fresh from the kit version it is pinned to (the one it was created from, or upgraded to), keeping itself and its keys. `--check` only proves a reset would pass its preflight. The old VM's image is removed once the new VM runs. |
| `troupe delete NAME` | Removes the agent after you type its name as shown ("Mr. Doyle", not `mr-doyle`): its VM and the VM's image, its keys, receipts, recovery backups, logs and the folder troupe wrote for it. The name is then free. It reminds you to revoke its keys at their providers and delete its Slack app. A sandbox troupe has no record of (a Lab, another tool's) is refused. |
| `troupe upgrade NAME` | Moves an agent created from a published kit onto the newest version of its kit (same MAJOR), keeping everything it has, then makes its seeded skills and scripts match that version; each edit of the agent's own that a seed replaces is kept in `~/.local/state/live-apply/NAME/`, so harvest its lessons into the kit before publishing that version. An agent already on the newest version is left as it is. Asks for any key the new version requires, and refuses a changed Slack app manifest or a new MAJOR (recreate the agent then). |
| `troupe resize NAME [--cpu N\|max] [--memory GiB\|max] [--storage GiB\|max] [--docker GiB\|max]` | Changes an agent's sizes, keeping everything it has: troupe records them and moves the agent into a new VM at them. `max` is as for `create`, with the agent's own VM not counted against it. The root disk can only grow; the new VM's Docker disk starts empty at any size (images and cache are rebuilt). With no sizes it is a plain move into a fresh VM. If the move fails before it begins, the old sizes stay. The old VM's image is removed once the new VM runs. |

`reset` and `delete` ask you to confirm, then for sudo before any work; `chat` needs no sudo.

### The resource budget

`create`, `start`, `resize` and `reset` first compare what the agent
needs with what the machine has, counting every sandbox sbx runs, troupe's or not:

| Resource | Counted | Available |
|---|---|---|
| Memory | every running VM's declared memory, plus 1.25 GiB each (a full VM's host memory peaks about 1 GiB above its guest size, and its `sbx exec` process holds about 100 MiB) | the machine's memory, minus the sandbox daemon's own and a 2 GiB reserve |
| CPUs | every running VM's vCPUs | the machine's CPU threads (`nproc`) and half again: VMs idle between bursts, so shared CPUs only slow a burst down (memory is never overcommitted) |
| Disk | what every VM disk may still grow (they are sparse), plus a new agent's disks | the free space on their filesystem, minus 10% of it |

A gateway unit that is up counts as running, since it boots its VM again within seconds. Over
budget, troupe shows by how much and asks you to confirm; `--force` confirms, for scripts, and
`reset --check` reports it as a failure without asking. It refuses what cannot work at all:
one agent wanting more memory or CPUs than the machine has, and a running sandbox whose size sbx
does not report. A host figure it cannot read (memory, the disks' filesystem) is noted and not
checked.

Public kits need no token: Docker, sbx and its daemon all read them without a login, which
troupe checks by reading the kit's manifest with an empty Docker configuration. A private
registry needs one token that can read the kits (on GitHub, a classic token with
`read:packages`). sbx pulls the VM's image only with its own registry credential, and troupe
reads the kit through Docker, so the first `create` asks for the token once and stores it in
both (`sbx secret set --registry`, `docker login`), each on stdin. When the registry says it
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
`org.host.troupe.kit`: a JSON document with a `format` number, the default sizes (`defaults`),
the settings (`settings`) and the services (`services`). troupe owns that format, and its dev
build's `troupe kit label DIR` is the label's only producer and a kit's check before it is
published ([development](docs/development.md)). Reading is tolerant and publishing is strict:
`create` skips a field it does not know, so a kit may add one without locking out installed
troupes, while `troupe kit label` refuses one. `format` grows only for a change an older troupe
must not ignore: a kit in a newer format is refused with "run `troupe update`", and a kit with
no label (published before the label existed) is refused as too old, for `create` and as the
target of an `upgrade`. An agent already on such a kit keeps working (`reset`, `resize`,
`secret`), from the files troupe kept when it was created.

## Resetting and resizing

`troupe reset NAME` lets the agent finish its current work, deletes its VM and creates a fresh
one from its kit and seeds, wires its keys again, sets up Slack and its kit, and starts it.
`troupe resize NAME` moves the agent into a new VM and keeps its state: a quiesced Hermes backup
and a workspace archive of the old VM, its removal (authorized only by that backup), the new
VM, the state and workspace restored, keys and Slack wired (the Slack app's scopes and boundary
were proven at create, so a move checks only the VM's side), then one model turn through the
moved agent proves it works; nothing asks you after sudo. Hermes is updated in the new VM only
when its image lacks the agent's commit. The quiesced pre-move backup stays with the receipts
as the restore point. Each step of either leaves a receipt, so an interrupted run resumes when
run again. Before any downtime, a resize checks the host can hold both archives above a 50 GiB
reserve, counting what the root filesystem actually holds (as the VM reports it, plus a tenth)
rather than its declared size, so an agent with a large, mostly empty disk can still move; each
archive is still capped while it streams, whatever the VM said.

`troupe reset NAME --check` proves the reset's preflight would pass (sandboxd, the keys, the
units, the machine's budget and the kit) and changes nothing but the host's build cache: no
prompt, no sudo, no exec into the VM. `--yes` answers reset's question, for scripts; `--force`,
as in every command, only confirms an agent over the machine's budget.

## Secrets

`troupe secret set AGENT SERVICE` asks for a key without showing it, stores it at the agent's
[key protection](#key-protection) and gives the agent's sandbox access to it; `troupe secret
check AGENT` proves every key stored, readable by sandboxd and wired, without reading one. An agent's
services are those its kit's label declares: native ones, which sbx injects for the
hosts named, and placeholders, which the agent sees as a stand-in value that sbx replaces on
the way out.

### Key protection

Keys live under `~/.local/state/credentials/NAME/`, in private folders. `create` keeps each new
agent's keys the strongest way the machine offers, records it in that folder's `tier` file
(none means TPM: agents created before tiers), and keeps it for the agent's life:

| Tier | When | Key file | sandboxd reads it with | A copy of the disk |
|---|---|---|---|---|
| TPM | `has-tpm2` reports full support (`systemd-analyze`, or `systemd-creds` on 256), systemd 256+ | `SERVICE.cred`, sealed by the TPM and the host key | `systemd-creds --user decrypt` | cannot read it |
| Host key | `systemd-creds` without a usable TPM, systemd 256+ | `SERVICE.cred`, encrypted with the root-only host key | `systemd-creds --user decrypt` | can read it (the host key is on it) |
| File | neither | `SERVICE.key`, plain, read only by you (`0400`) | `cat` | can read it |

Below the TPM, `create` says what the keys will get and asks, before sudo or any other setup;
anything but yes, or no terminal to ask on, stops it with nothing done. No flag skips that
question. Each tier accepts only its own file format, so a weaker file never stands in for a
stronger agent's key. In every tier, anything running as your user, or as root, can read the
keys: the TPM protects against a copied disk, not against this machine's own accounts.

In every tier, sandboxd reads a key when an agent first needs it and goes on using its copy
for five minutes, then reads it again on the next request. It does not read it for every
request: a TPM unseals one key at a time for the whole machine, about a second each, so
agents working at once would wait on each other. That copy lives in sandboxd's memory, not
in a file troupe or sbx writes; memory can still reach swap or a crash dump, which the "copy
of the disk" column does not cover. A key you rotate with `troupe secret set` reaches a
running agent within five minutes: keep the old key valid at the provider until then. A
leaked key is the opposite case: revoke it at the provider at once, and the agent's requests
fail until it has the new one.

## Security model

Each agent fully controls its own VM, so everything that comes out of one is untrusted:
answers, files, logs, names. troupe holds these lines:

- A compromised agent cannot harm the host, other agents or the operator's data. A
  compromised agent breaking only its own `reset` or `resize` is accepted: it can already
  break itself.
- The host never parses VM data beyond small, size-capped JSON answers, decoded into typed
  values with counted lists. Archives from a VM are only hashed and stored on the host. They
  are checked and unpacked inside a VM, with the same parser the restore uses.
- Every stream from a VM is size-capped and never writes into a free-space reserve. Every
  wait has a deadline.
- VM text reaches a terminal or a log only escaped. Secrets travel only on stdin, or in the
  environment of the one host tool that uses them, never in arguments, logs or output.
- `troupe chat` is the one exception to escaping: it is the operator's own session with the
  agent, like `sbx exec -it`, so the chat's bytes reach the terminal raw. It runs only for an
  agent that is already running.
- On the microsandbox backend an agent's keys are in the memory and the environment of its
  VM's host process (`msb`), which runs as the host user, for as long as the VM runs. At each
  start `msb` also writes them to a temporary file it has already unlinked; troupe points that
  at `/dev/shm`, so it is in memory and never on a disk. They are in no file under `msb`'s
  state. Hosts a key is not for are checked by the name in the TLS handshake
  only: their requests are not decrypted, so a placeholder sent to one of them is not
  noticed. The placeholder is never the key.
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

## The microsandbox backend (experimental)

`troupe create TYPE --name NAME --backend microsandbox` runs the new agent's VM with
[microsandbox](https://github.com/superradcompany/microsandbox) (`msb`) instead of Docker
Sandbox. The backend is recorded with the agent and cannot be changed later. It is experimental:
`create`, `start`, `stop`, `chat`, `drain` and `delete` work on such an agent; `reset`, `resize`,
`upgrade`, `restart`, `reseed` and `secret` are refused on it for now. It needs a published kit
whose native services are ones troupe knows the variable of (`venice`, `github`). Docker Sandbox
must still be installed and healthy: the machine's checks and its budget read it.

What differs from a Docker Sandbox agent:

- **The VM.** troupe builds the VM's image with Docker from the pinned kit (adding systemd and
  the agent's seeds), hands it to `msb` and keeps no copy in Docker. `msb`'s state (the VM's
  disks, the image) lives in `~/.troupe/msb` (a private folder of troupe's own: `msb` refuses one under a folder another account could write to, as `~/.local` often is), apart from any `msb` you use yourself.
- **The gateway.** The VM runs systemd, and the gateway is a service of it. The host unit is
  `hermes-vm@NAME.service`: it starts the VM (`troupe vm start`) and stops it (`troupe vm stop`,
  which stops the gateway first). The VM needs no daemon and no holder: it is one process,
  and it keeps running with nothing attached.
- **Keys.** `msb` takes each key from the environment of the command that starts the VM, keeps
  it in the VM's process and gives the VM a placeholder (for a native key the same `proxy-managed` the kits send on Docker Sandbox). troupe decrypts the
  keys only for that command, at every start.
- **Network.** Only DNS and HTTPS (port 443) to public addresses leave the VM. `msb` decrypts
  HTTPS only to the hosts a key is for, to put the key in; every other host's TLS passes
  untouched, so containers and builds inside the VM need no extra certificate. This needs an
  `msb` whose TLS bypass list takes `*` to mean "every host no secret names"
  (upstream [issue 2349](https://github.com/superradcompany/microsandbox/issues/2349)). An `msb`
  without it accepts the `*` and inspects every host instead, so `create` checks from inside
  the new VM which certificate a host with no key presents, and refuses the VM when it is
  `msb`'s own.

It needs `msb` on `PATH` or in `~/.local/bin`, and the installer's `hermes-vm@.service` (run the
installer again after upgrading troupe). `troupe doctor` does not check `msb` yet.

## Build

troupe is one static binary with no runtime dependencies. Building needs Go 1.26 or newer:

```bash
CGO_ENABLED=0 go build -o ~/.local/bin/troupe ./cmd/troupe
```

## Where troupe keeps things

An agent's environment lives in troupe's data folder (`$XDG_DATA_HOME/troupe`, else
`~/.local/share/troupe`): `agents/NAME/` composes its published kit, pinned by version, and
itself; troupe keeps that kit's files in `kits/TYPE-VERSION/`. Machine settings (`timezone`,
`collector-timer`, `registry`, `slack-boundary-public`, `slack-boundary-private`) live in
`~/.config/troupe/config.json`; change them with `troupe config`. Keys are kept under
`~/.local/state/credentials/NAME/` ([key protection](#key-protection)).

## Host and guest

On the host troupe needs only Linux with systemd, `sbx` and sudo (`start` and `stop` ask for it
once), ideally `systemd-creds` with a TPM for keys ([key protection](#key-protection)), and the docker CLI with buildx for `create`,
`reset` and `resize` (`create` pulls the agent's published kit to read it; `reset` and `resize`
also build the agent's own small kit into the host's build cache, the one `sbx env create` uses,
before the old VM is removed);
it never runs Python there. Inside each VM it
installs its guest jobs (`guest/`) and runs them on Hermes's own Python, because they call
Hermes's functions.
