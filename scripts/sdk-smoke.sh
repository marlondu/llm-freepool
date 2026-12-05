#!/usr/bin/env bash
# Run the official SDK smoke tests against a running gateway
# (AT-4/AT-5, plus the Responses endpoint from FR-6.11).
#
#   GATEWAY_URL=http://127.0.0.1:8787 GW_ADMIN_TOKEN=... ./scripts/sdk-smoke.sh
#
# If GATEWAY_KEY is not set and an admin token is available, a throwaway key is
# minted through the admin API, so the check works against a gateway that
# enforces client keys (the default).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

GATEWAY_URL="${GATEWAY_URL:-http://127.0.0.1:8787}"
ADMIN_URL="${GATEWAY_URL%/v1}"

if [[ -z "${GATEWAY_KEY:-}" ]]; then
  if [[ -n "${GW_ADMIN_TOKEN:-}" ]]; then
    GATEWAY_KEY=$(curl -sS -X POST \
      -H "Authorization: Bearer $GW_ADMIN_TOKEN" -H "X-Gateway-CSRF: 1" \
      -H 'Content-Type: application/json' \
      -d '{"label":"sdk-smoke"}' \
      "$ADMIN_URL/admin/api/keys" | python3 -c 'import sys,json;print(json.load(sys.stdin)["secret"])')
    echo "minted a throwaway key for the smoke test"
  else
    echo "no GATEWAY_KEY and no GW_ADMIN_TOKEN: sending unauthenticated requests" >&2
  fi
fi
export GATEWAY_KEY

if [[ ! -x .venv-smoke/bin/python ]]; then
  uv venv .venv-smoke
  uv pip install --python .venv-smoke/bin/python -q openai anthropic
fi

echo "=== OpenAI SDK against $GATEWAY_URL/v1 ==="
GATEWAY_URL="$GATEWAY_URL/v1" .venv-smoke/bin/python scripts/sdk-smoke.py

echo
echo "=== Responses SDK against $GATEWAY_URL/v1 ==="
GATEWAY_URL="$GATEWAY_URL/v1" .venv-smoke/bin/python scripts/sdk-smoke-responses.py

echo
echo "=== Anthropic SDK against $GATEWAY_URL ==="
.venv-smoke/bin/python scripts/sdk-smoke-anthropic.py