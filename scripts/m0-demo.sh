#!/usr/bin/env bash
# M0 spike demo: discovery -> free classification -> pool -> routing ->
# streaming pass-through -> failover, all against the local mock relay.
#
#   ./scripts/m0-demo.sh
#
# Requires: Go on PATH (see README), curl.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

MOCK_ADDR=127.0.0.1:9099
GW_ADDR=127.0.0.1:8787
BIN="$ROOT/bin"
LOG="$ROOT/tmp/m0"
mkdir -p "$BIN" "$LOG"

cleanup() {
  [[ -n "${GW_PID:-}" ]] && kill "$GW_PID" 2>/dev/null
  [[ -n "${MOCK_PID:-}" ]] && kill "$MOCK_PID" 2>/dev/null
  wait 2>/dev/null
}
trap cleanup EXIT

step() { printf '\n=== %s ===\n' "$1"; }

echo "building..."
go build -o "$BIN/mockupstream" ./cmd/mockupstream || exit 1
go build -o "$BIN/gateway" ./cmd/gateway || exit 1

step "start mock relay (3 chunks, 400ms apart, 429 for mock/alpha:free)"
"$BIN/mockupstream" -addr "$MOCK_ADDR" -chunks 3 -delay 400ms -fail-model 'mock/alpha:free' \
  >"$LOG/mock.log" 2>&1 &
MOCK_PID=$!

# The gateway discovers at startup, so the relay must be listening first.
for _ in $(seq 1 50); do
  curl -sf "http://$MOCK_ADDR/models" >/dev/null 2>&1 && break
  sleep 0.1
done

step "start gateway (discovery at startup, only free models)"
"$BIN/gateway" -addr "$GW_ADDR" -source-base "http://$MOCK_ADDR" -upstream "http://$MOCK_ADDR" \
  -discover-on-start -only-free -refresh 0 >"$LOG/gateway.log" 2>&1 &
GW_PID=$!

for _ in $(seq 1 50); do
  curl -sf "http://$GW_ADDR/healthz" >/dev/null 2>&1 && break
  sleep 0.1
done
step "1. discovery + free classification (gateway log)"
grep -E 'discovery complete|gateway listening' "$LOG/gateway.log" || true

step "2. pool exposed as OpenAI /v1/models"
curl -sS "http://$GW_ADDR/v1/models" | python3 -m json.tool

step "3. readiness (pool composition by state)"
curl -sS "http://$GW_ADDR/readyz" | python3 -m json.tool

step "4. streaming: timestamps should show ~400ms gaps between chunks"
curl -sS -N -H 'Content-Type: application/json' \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}' \
  "http://$GW_ADDR/v1/chat/completions" |
  while IFS= read -r line; do
    [[ -z "$line" ]] && continue
    printf '%s  %s\n' "$(date +%H:%M:%S.%3N)" "${line:0:110}"
  done

step "5. failover: force the newest free model, which the mock 429s"
echo '--- requested: mock/alpha:free (returns 429), expect it to fall through to beta ---'
curl -sS -D "$LOG/failover.headers" -H 'Content-Type: application/json' \
  -d '{"model":"mock/alpha:free","messages":[{"role":"user","content":"hi"}]}' \
  "http://$GW_ADDR/v1/chat/completions" | python3 -m json.tool
echo '--- gateway response headers ---'
grep -iE '^(HTTP/|x-gateway-)' "$LOG/failover.headers"

step "6. pool state after the failure (alpha should be degraded)"
curl -sS "http://$GW_ADDR/readyz" | python3 -m json.tool

step "7. scheduler history (periodic discovery job)"
grep -E 'job finished|job failed' "$LOG/gateway.log" || echo "(refresh disabled in this run: -refresh 0)"

printf '\nlogs: %s\n' "$LOG"