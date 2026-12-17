#!/bin/sh
# troupe's installer: puts troupe in ~/.local/bin, checks this machine with troupe doctor, has
# troupe download the microsandbox it needs, and installs troupe's systemd unit,
# hermes-vm@.service, which runs each agent's VM (and removes the one earlier versions used,
# hermes-gateway@.service). Refuses a machine that cannot host agents; on any failure or
# interruption the troupe binary that was there before is put back (a unit already written stays,
# and a later run finishes it).
#
#   sh install.sh                          the latest release
#   TROUPE_BINARY=PATH sh install.sh       a troupe binary built here
#
# TROUPE_RELEASE overrides where releases are downloaded from (troupe-linux-amd64 and SHA256SUMS).
# The whole script is one function, called on its last line: a download cut short runs nothing.
set -eu

main() {
  release=${TROUPE_RELEASE:-https://github.com/starknet-innovation/troupe/releases/latest/download}
  bin_dir="$HOME/.local/bin"
  target="$bin_dir/troupe"
  unit_dir=${TROUPE_UNIT_DIR:-/etc/systemd/system}

  # 1. A machine and a user troupe can run as, before anything is downloaded.
  [ "$(id -u)" -ne 0 ] || die "run the installer as the user who will own the agents, not root; it asks for sudo when it needs it"
  [ "$(uname -s)" = Linux ] || die "troupe runs on Linux; this is $(uname -s)"
  case "$(uname -m)" in
    x86_64 | amd64) ;;
    *) die "troupe's agents need an x86_64 CPU; this is $(uname -m)" ;;
  esac

  work=$(mktemp -d)
  replaced="" previous="" finished="" was=""
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM HUP

  # 2. The binary: one built here, or the release's, checked against the release's checksum
  #    (which catches a corrupted download; it comes from the same place as the binary).
  if [ -n "${TROUPE_BINARY:-}" ]; then
    [ -f "$TROUPE_BINARY" ] || die "TROUPE_BINARY is not a file: $TROUPE_BINARY"
    cp "$TROUPE_BINARY" "$work/troupe"
  else
    command -v curl >/dev/null 2>&1 || die "curl is needed to download troupe"
    curl -fsSL "$release/troupe-linux-amd64" -o "$work/troupe" || die "could not download $release/troupe-linux-amd64"
    curl -fsSL "$release/SHA256SUMS" -o "$work/SHA256SUMS" || die "could not download $release/SHA256SUMS"
    want=$(awk '$2 == "troupe-linux-amd64" || $2 == "*troupe-linux-amd64" { print $1 }' "$work/SHA256SUMS")
    got=$(sha256sum "$work/troupe" | awk '{ print $1 }')
    [ -n "$want" ] && [ "$want" = "$got" ] || die "the download does not match the release's checksum; nothing was installed"
  fi
  chmod 755 "$work/troupe"

  mkdir -p "$bin_dir"
  if [ -e "$target" ]; then
    was=$("$target" version 2>/dev/null) || was="" # an update says what it replaced
    previous="$work/previous"
    cp -p "$target" "$previous"
  fi
  # Recorded before the move: an interruption right after it still puts the old troupe back.
  replaced=1
  cp "$work/troupe" "$bin_dir/.troupe.new"
  mv "$bin_dir/.troupe.new" "$target"
  say "installed $("$target" version) in $target"

  # 3. This machine: hardware troupe cannot do without fails, and the install is undone.
  if ! "$target" doctor > "$work/doctor" 2>&1; then
    cat "$work/doctor" >&2
    die "this machine cannot host agents (FAILED above)"
  fi

  # 4. The microsandbox this troupe runs VMs on. Now, not when first needed: after an update the
  #    first need could be an agent's stop while the machine shuts down.
  "$target" vm fetch || die "microsandbox, which runs the agents' VMs, could not be downloaded (above)"

  # 5. troupe's systemd unit, the template every agent's VM runs from, written when missing or
  #    changed. Nothing is started: an agent's own instance starts with the agent. sudo is asked
  #    for only when the unit must change, or when the retired one, whose commands troupe no
  #    longer has, is still there. Any other unit is not troupe's to touch.
  unit=hermes-vm@.service retired=hermes-gateway@.service
  "$target" units render "$unit" > "$work/$unit"
  if ! cmp -s "$work/$unit" "$unit_dir/$unit" || [ -e "$unit_dir/$retired" ]; then
    say "installing troupe's systemd unit $unit (sudo)"
    # A passwordless sudo is asked nothing: sudo-rs (Ubuntu 26.04's) prompts on -v even under
    # NOPASSWD, for a password a cloud user (EC2's ubuntu) does not have.
    sudo -n true 2>/dev/null || sudo -v || die "sudo is needed to install troupe's systemd unit"
    sudo install -m 644 "$work/$unit" "$unit_dir/$unit"
    if [ -e "$unit_dir/$retired" ]; then
      say "removing the retired unit $retired"
      # With the links that would start its instances at boot.
      sudo rm -f "$unit_dir/$retired" "$unit_dir"/multi-user.target.wants/hermes-gateway@*.service
    fi
    sudo systemctl daemon-reload
    "$target" doctor > "$work/doctor" 2>&1 || true
  fi
  finished=1

  # 6. What is left for the user, and the next step.
  grep 'ACTION' "$work/doctor" || true
  case ":$PATH:" in
    *":$bin_dir:"*) ;;
    *) say "add $bin_dir to your PATH (for example in ~/.profile) to run troupe by name" ;;
  esac
  if [ -z "$previous" ]; then
    say "done. Next: troupe create TYPE --name NAME (troupe create --help)"
  else
    say "done. $("$target" version) replaced ${was:-the previous troupe}"
  fi
}

say() { printf 'troupe install: %s\n' "$*"; }
die() {
  printf 'troupe install: %s\n' "$*" >&2
  exit 1
}

# cleanup runs on every exit: an install that did not finish puts back the troupe that was there
# before (or removes the new one).
cleanup() {
  if [ -n "${replaced:-}" ] && [ -z "${finished:-}" ]; then
    if [ -n "${previous:-}" ]; then
      mv "$previous" "$target"
      say "put back the troupe that was here before" >&2
    else
      rm -f "$target"
      say "troupe was not installed" >&2
    fi
  fi
  rm -rf "${work:-}"
}

main "$@"
