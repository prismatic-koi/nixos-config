#!/usr/bin/env bash
# Install NixOS on a new host with nixos-anywhere. Give the host the hybrid
# sops identity, so that sops-nix can decrypt the secrets at first boot.
# Run this script from the root of the repository.
set -euo pipefail
umask 077

usage() {
  cat >&2 <<EOF
Usage: $(basename "$0") <host> <ssh-target>

  <host>        The host name in the flake, for example: tui
  <ssh-target>  The SSH target of the installer, for example: nixos@10.93.121.4

Environment:
  SOPS_AGE_KEY_FILE      The local sops key file.
                         Default: \$HOME/.config/sops/age/keys.txt
  NIXOSANYWHERE_DRY_RUN  Unset or empty: run the install.
                         1: print the --extra-files tree and stop
                         before nixos-anywhere runs.
                         Any other value: exit with an error.
EOF
}

if [[ $# -ne 2 || -z $1 || -z $2 ]]; then
  usage
  exit 2
fi
host=$1
ssh_target=$2

dry_run=${NIXOSANYWHERE_DRY_RUN:-}
if [[ -n $dry_run && $dry_run != 1 ]]; then
  echo "Error: NIXOSANYWHERE_DRY_RUN must be unset, empty, or 1. It is: '$dry_run'" >&2
  exit 2
fi

key_file=${SOPS_AGE_KEY_FILE:-$HOME/.config/sops/age/keys.txt}
hybrid_prefix='AGE-SECRET-KEY-PQ-1'

if ! command -v age-keygen >/dev/null; then
  echo "Error: age-keygen is not in PATH." >&2
  exit 1
fi

if [[ ! -r $key_file ]]; then
  echo "Error: The sops key file is not readable: $key_file" >&2
  exit 1
fi

count=$(grep -c -e "^$hybrid_prefix" -- "$key_file" || true)
if [[ $count != 1 ]]; then
  echo "Error: The sops key file must hold exactly 1 hybrid identity (a line that starts with $hybrid_prefix)." >&2
  echo "The file holds ${count:-0}: $key_file" >&2
  exit 1
fi

temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT
# Exit on INT and TERM, so that the EXIT trap deletes the temporary directory.
trap 'exit 130' INT
trap 'exit 143' TERM

# tar in nixos-anywhere copies these directory modes to the new host.
# Set them explicitly, because the umask makes new directories 0700.
install -d -m 0755 \
  "$temp/persist" \
  "$temp/persist/system" \
  "$temp/persist/system/var" \
  "$temp/persist/system/var/lib"
sops_dir="$temp/persist/system/var/lib/sops-nix"
install -d -m 0700 "$sops_dir"

grep -e "^$hybrid_prefix" -- "$key_file" >"$sops_dir/key.txt"
chmod 0600 "$sops_dir/key.txt"

# Discard the stderr of age-keygen, so that no error message can show the key.
if ! recipient=$(age-keygen -y "$sops_dir/key.txt" 2>/dev/null); then
  echo "Error: The hybrid identity in the sops key file is not valid: $key_file" >&2
  exit 1
fi
echo "Hybrid recipient (abbreviated): ${recipient:0:40}...${recipient: -12}"

if [[ $dry_run == 1 ]]; then
  echo "Dry run. The --extra-files tree is:"
  (cd "$temp" && find . -exec ls -ld {} +)
  exit 0
fi

nix run github:nix-community/nixos-anywhere -- --extra-files "$temp" --flake ".#$host" "$ssh_target"
