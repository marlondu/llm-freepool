#!/usr/bin/env bash
# NFR-1 load check: quantifies the gateway's own overhead by running the same
# workload directly against the mock relay and through the gateway.
#
#   ./scripts/loadtest.sh            # default: c=8 json+stream, c=100 stream
#
# Everything runs against the local mock, so no upstream quota is spent.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

MOCK_ADDR=127.0.0.1:9096
GW_ADDR=127.0.0.1:8792
WORK="$ROOT/tmp/loadtest"
BIN="$ROOT/bin"
export PATH="$PATH:/usr/local/go/bin"

mkdir -p "$WORK" bin
go build -o bin/gateway ./cmd/gateway || exit 1
go build -o bin/mockupstream ./cmd/mockupstream || exit 1
go build -o bin/loadgen ./cmd/loadgen || exit 1

cleanup() {
  [[ -n "${GW_PID:-}" ]] && kill "$GW_PID" 2>/dev/null
  [[ -n "${MOCK_PID:-}" ]] && kill "$MOCK_PID" 2>/dev/null
  wait 2>/dev/null
}
trap cleanup EXIT

step() { printf '\n=== %s ===\n' "$1"; }

# A relay with no artificial delay, so the numbers reflect gateway work rather
# than upstream thinking time.
"$BIN/mockupstream" -addr "$MOCK_ADDR" -chunks 4 -delay 5ms >"$WORK/mock.log" 2>&1 &
MOCK_PID=$!
for _ in $(seq 1 50); do curl -sf "http://$MOCK_ADDR/models" >/dev/null 2>&1 && break; sleep 0.1; done

cat > "$WORK/config.json" <<EOF2
{
  "state_dir": "$WORK/state",
  "server": { "bind": "127.0.0.1", "port": 8792 },
  "sources": [{ "id": "mock", "type": "openai_compatible", "base_url": "http://$MOCK_ADDR",
                "protocols": ["openai", "anthropic"], "rpm_limit": 0 }],
  "probe": { "daily_l2_limit_per_source": 10 },
  "security": { "require_client_key": true, "admin_token_env": "GW_ADMIN_TOKEN" }
}
EOF2

GW_ADMIN_TOKEN=loadtest-admin "$BIN/gateway" serve -config "$WORK/config.json" \
  -discover-on-start -probe-on-start >"$WORK/gateway.log" 2>&1 &
GW_PID=$!
for _ in $(seq 1 80); do curl -sf "http://$GW_ADDR/healthz" >/dev/null 2>&1 && break; sleep 0.1; done

KEY=$(curl -sS -X POST -H "Authorization: Bearer loadtest-admin" -H "X-Gateway-CSRF: 1" \
  -H 'Content-Type: application/json' -d '{"label":"loadgen","rpm_limit":0}' \
  "http://$GW_ADDR/admin/api/keys" | python3 -c 'import sys,json;print(json.load(sys.stdin)["secret"])')

step "baseline: direct to the mock relay (no gateway)"
"$BIN/loadgen" -url "http://$MOCK_ADDR" -mode direct -stream=false -concurrency 8 -duration 5s
"$BIN/loadgen" -url "http://$MOCK_ADDR" -mode direct -stream=true  -concurrency 8 -duration 5s

step "through the gateway"
"$BIN/loadgen" -url "http://$GW_ADDR/v1" -key "$KEY" -mode gateway -stream=false -concurrency 8 -duration 5s
"$BIN/loadgen" -url "http://$GW_ADDR/v1" -key "$KEY" -mode gateway -stream=true  -concurrency 8 -duration 5s

step "concurrency target from NFR-1 (>= 100 concurrent streams)"
"$BIN/loadgen" -url "http://$GW_ADDR/v1" -key "$KEY" -mode gateway -stream=true -concurrency 100 -duration 8s

step "anthropic protocol through the gateway (native passthrough)"
"$BIN/loadgen" -url "http://$GW_ADDR" -key "$KEY" -mode gateway -protocol anthropic -stream=true -concurrency 32 -duration 5s

step "gateway metrics after the run"
curl -sS "http://$GW_ADDR/metrics" | grep -E '^gateway_(requests_total|requests_in_flight|request_duration_seconds_count)' | head -8
