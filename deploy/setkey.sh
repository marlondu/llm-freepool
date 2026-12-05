#!/usr/bin/env bash
# Install an upstream credential into the encrypted store, read from stdin.
#
# Why a separate script: the value must arrive on stdin only. Passing it as an
# argument would expose it in `ps` output on the target host for the lifetime of
# the command, and putting it in a command string risks it reaching shell
# history and logs.
#
# Since D23 the credential lives in $STATE_DIR/secrets.json (AES-256-GCM), not
# in /etc/llm-api-gateway/env. This script is a thin wrapper over
# `gateway setkey -value -` so the deployment flow keeps one entry point.
set -euo pipefail

PREFIX="${PREFIX:-/opt/llm-api-gateway}"
STATE="${STATE_DIR:-/var/lib/llm-api-gateway}"
CONF="${CONFIG:-$STATE/config.json}"
SOURCE="${1:-openrouter}"
NAME="${2:-$SOURCE}"

[[ -f "$CONF" ]] || { echo "config $CONF does not exist; run install.sh first" >&2; exit 1; }
[[ -x "$PREFIX/bin/gateway" ]] || { echo "$PREFIX/bin/gateway is missing" >&2; exit 1; }

# Refuse an empty value: a blank credential looks configured but authenticates
# nothing, and the failure would only surface later as 401s from the upstream.
value="$(cat)"
[[ -n "${value//[[:space:]]/}" ]] || { echo "refusing to install an empty credential" >&2; exit 1; }

printf '%s' "$value" | sudo -u llm-gateway "$PREFIX/bin/gateway" setkey \
  -config "$CONF" -source "$SOURCE" -name "$NAME" -value -

echo "--- store location and permissions only ---"
sudo ls -l "$STATE/secrets.json" "$STATE/secrets.key"