#!/usr/bin/env bash
# Generate a local-only versioned AES-256-GCM keyring for the invitation outbox.
# The file is written with mode 0444 (no group/world write) inside a 0700
# directory so both the host user and the non-root Compose API user can read it.
# Never commit the generated key file or reuse it outside local development.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
target="${1:-$repo_root/.local/outbox-keyring.json}"
dir="$(dirname "$target")"

umask 077
mkdir -p "$dir"
chmod 700 "$dir"
if [ -e "$target" ]; then
    echo "keyring already exists: $target" >&2
    exit 0
fi
key="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '\n=')"
printf '{"current":"k1","keys":{"k1":"%s"}}\n' "$key" > "$target"
chmod 0444 "$target"
echo "generated local invitation outbox keyring: $target"
