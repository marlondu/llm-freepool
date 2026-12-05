#!/usr/bin/env bash
# M1 end-to-end demo: discovery -> free classification -> pool persistence ->
# probing (L0/L1/L2 under a budget) -> state machine -> serving -> streaming ->
# failover, all against the local mock relay so no upstream quota is spent.
#
#   ./scripts/demo.sh
#
# Requires: go on PATH, curl, python3 (only for pretty-printing JSON).
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

MOCK_ADDR=127.0.0.1:9099
GW_ADDR=127.0.0.1:8790
export GW_ADMIN_TOKEN="${GW_ADMIN_TOKEN:-demo-admin-token}"
BIN="$ROOT/bin"
WORK="$ROOT/tmp/m1"
CFG="$WORK/config.json"
export PATH="$PATH:/usr/local/go/bin"

rm -rf "$WORK"
mkdir -p "$BIN" "$WORK"

cleanup() {
  [[ -n "${GW_PID:-}" ]] && kill "$GW_PID" 2>/dev/null
  [[ -n "${GW2_PID:-}" ]] && kill "$GW2_PID" 2>/dev/null
  [[ -n "${MOCK_PID:-}" ]] && kill "$MOCK_PID" 2>/dev/null
  wait 2>/dev/null
}
trap cleanup EXIT

step() { printf '\n=== %s ===\n' "$1"; }

step "build"
# One build path for every artifact (see scripts/acceptance.sh).
make build >/dev/null || exit 1

step "config (probe budget deliberately small to show the guard)"
cat > "$CFG" <<EOF
{
  "state_dir": "$WORK/state",
  "server": { "bind": "127.0.0.1", "port": 8790 },
  "sources": [{
    "id": "mock",
    "name": "Mock relay",
    "type": "openai_compatible",
    "base_url": "http://$MOCK_ADDR",
    "rpm_limit": 60
  }],
  "probe": {
    "enabled": true,
    "daily_l2_limit_per_source": 3,
    "concurrency": 2,
    "trust_l1": true,
    "levels": ["L0", "L1", "L2"],
    "interval_seconds": 300
  },
  "policy": {
    "only_free": true,
    "require_probe_pass": true,
    "max_attempts": 2,
    "breaker": { "min_samples": 3, "error_rate": 0.6, "cooldown_seconds": 30 }
  }
}
EOF
cat "$CFG"

step "start mock relay (3 chunks / 400ms; 429 for mock/alpha:free)"
"$BIN/mockupstream" -addr "$MOCK_ADDR" -chunks 3 -delay 400ms -fail-model 'mock/alpha:free' \
  >"$WORK/mock.log" 2>&1 &
MOCK_PID=$!
for _ in $(seq 1 50); do
  curl -sf "http://$MOCK_ADDR/models" >/dev/null 2>&1 && break
  sleep 0.1
done

step "1. discover: fetch the catalog and keep only free models (FR-2)"
"$BIN/freepool" discover -config "$CFG"

step "2. pool: everything is a candidate — nothing serves before probing (FR-5.1 rule 5)"
"$BIN/freepool" pool -config "$CFG"

step "3. probe: L0 -> L1 (no quota) -> L2, stopping at the daily budget (FR-3)"
"$BIN/freepool" probe -config "$CFG" -force

step "4. pool: the 429'd model is degraded, one candidate hit the budget"
"$BIN/freepool" pool -config "$CFG"

step "5. persistence: state on disk, with a timestamped backup (FR-12.2/12.3)"
ls -l "$WORK/state" | tail -n +2
printf 'backups: '
ls -1 "$WORK/state/backups" | tr '\n' ' '
printf '\n'

step "8. streaming: timestamps show ~400ms gaps (NFR-1)"
"$BIN/freepool" serve -config "$CFG" -discover-on-start -probe-on-start \
  >"$WORK/freepool.log" 2>&1 &
GW_PID=$!
for _ in $(seq 1 60); do
  curl -sf "http://$GW_ADDR/healthz" >/dev/null 2>&1 && break
  sleep 0.1
done

step "6. client auth: unauthenticated requests are refused (FR-10.1)"
curl -sS -o /dev/null -w 'no key        -> %{http_code}\n' -X POST \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' \
  "http://$GW_ADDR/v1/chat/completions"

step "7. create a client key through the admin API (secret is shown once)"
CLIENT_KEY=$(curl -sS -X POST \
  -H "Authorization: Bearer $GW_ADMIN_TOKEN" -H "X-Gateway-CSRF: 1" \
  -H 'Content-Type: application/json' \
  -d '{"label":"demo","model_allowlist":["*:free"],"rpm_limit":120}' \
  "http://$GW_ADDR/admin/api/keys" | python3 -c 'import sys,json;print(json.load(sys.stdin)["secret"])')
printf 'key prefix    -> %s…\n' "${CLIENT_KEY:0:12}"
curl -sS -o /dev/null -w 'with key      -> %{http_code}\n' -X POST \
  -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' \
  "http://$GW_ADDR/v1/chat/completions"

curl -sS -N -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}' \
  "http://$GW_ADDR/v1/chat/completions" |
  while IFS= read -r line; do
    [[ -z "$line" ]] && continue
    printf '%s  %s\n' "$(date +%H:%M:%S.%3N)" "${line:0:110}"
  done

step "9. failover: a 429 on the first choice falls through to the next (FR-5.3)"
curl -sS -D "$WORK/failover.headers" -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"mock/alpha:free","messages":[{"role":"user","content":"hi"}]}' \
  "http://$GW_ADDR/v1/chat/completions" | python3 -m json.tool
printf '%s\n' "$(grep -iE '^(HTTP/|x-gateway-)' "$WORK/failover.headers")"

step "10. capability gating: a tools request skips the newest model (FR-5.2)"
printf 'plain request  -> '
curl -sS -D /dev/stderr -o /dev/null -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' \
  "http://$GW_ADDR/v1/chat/completions" 2>&1 | grep -i '^x-gateway-model' | tr -d '\r'
printf 'tools request  -> '
curl -sS -D /dev/stderr -o /dev/null -H "Authorization: Bearer $CLIENT_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]}' \
  "http://$GW_ADDR/v1/chat/completions" 2>&1 | grep -i '^x-gateway-model' | tr -d '\r'

step "11. routing decisions are logged with their score (FR-5.7)"
grep -E 'route selected' "$WORK/freepool.log" | tail -3

step "12. request outcomes are written back into the pool (FR-4.2)"
"$BIN/freepool" pool -config "$CFG"

step "13. readiness reflects the pool state machine (FR-11.5)"
curl -sS "http://$GW_ADDR/readyz" | python3 -m json.tool | head -24

step "14. scheduler ran discovery and probing in the background (FR-7)"
grep -E 'job finished|discovery complete|probe run finished' "$WORK/freepool.log" | head -8

step "15. Anthropic entry, translated path (source declares only openai)"
KEY2=$(curl -sS -X POST \
  -H "Authorization: Bearer $GW_ADMIN_TOKEN" -H "X-Gateway-CSRF: 1" \
  -H 'Content-Type: application/json' -d '{"label":"native-demo"}' \
  "http://127.0.0.1:8791/admin/api/keys" | python3 -c 'import sys,json;print(json.load(sys.stdin)["secret"])')
mock_lines_before=$(wc -l <"$WORK/mock.log")
curl -sS -N -H "x-api-key: $KEY2" -H 'Content-Type: application/json' \
  -d '{"model":"auto","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}' \
  "http://$GW_ADDR/v1/messages" |
  while IFS= read -r line; do
    [[ -z "$line" ]] && continue
    printf '%s  %s\n' "$(date +%H:%M:%S.%3N)" "${line:0:100}"
  done
sleep 0.3
printf 'upstream endpoint hit: '
tail -n +"$((mock_lines_before + 1))" "$WORK/mock.log" | grep -oE 'streamed [0-9]+ (anthropic )?chunks' || echo "(none)"

step "16. Anthropic entry, native passthrough (source also declares anthropic)"
cat > "$WORK/config-native.json" <<EOF2
{
  "state_dir": "$WORK/state-native",
  "server": { "bind": "127.0.0.1", "port": 8791 },
  "sources": [{
    "id": "mock-native",
    "type": "openai_compatible",
    "base_url": "http://$MOCK_ADDR",
    "protocols": ["openai", "anthropic"],
    "count_tokens": true
  }],
  "probe": { "daily_l2_limit_per_source": 3 },
  "policy": { "only_free": true, "require_probe_pass": true, "max_attempts": 2 }
}
EOF2
"$BIN/freepool" serve -config "$WORK/config-native.json" -discover-on-start -probe-on-start \
  >"$WORK/freepool-native.log" 2>&1 &
GW2_PID=$!
for _ in $(seq 1 60); do
  curl -sf "http://127.0.0.1:8791/healthz" >/dev/null 2>&1 && break
  sleep 0.1
done
KEY2=$(curl -sS -X POST \
  -H "Authorization: Bearer $GW_ADMIN_TOKEN" -H "X-Gateway-CSRF: 1" \
  -H 'Content-Type: application/json' -d '{"label":"native-demo"}' \
  "http://127.0.0.1:8791/admin/api/keys" | python3 -c 'import sys,json;print(json.load(sys.stdin)["secret"])')
mock_lines_before=$(wc -l <"$WORK/mock.log")
curl -sS -N -H "x-api-key: $KEY2" -H 'Content-Type: application/json' \
  -d '{"model":"auto","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}' \
  "http://127.0.0.1:8791/v1/messages" |
  while IFS= read -r line; do
    [[ -z "$line" ]] && continue
    printf '%s  %s\n' "$(date +%H:%M:%S.%3N)" "${line:0:100}"
  done
sleep 0.3
printf 'upstream endpoint hit: '
tail -n +"$((mock_lines_before + 1))" "$WORK/mock.log" | grep -oE 'streamed [0-9]+ (anthropic )?chunks' || echo "(none)"
kill "$GW2_PID" 2>/dev/null; wait "$GW2_PID" 2>/dev/null; GW2_PID=

step "17. management API, console and metrics (FR-8 / FR-9 / FR-11)"
printf 'admin status  -> '
curl -sS -H "Authorization: Bearer $GW_ADMIN_TOKEN" "http://$GW_ADDR/admin/api/status" |
  python3 -c 'import sys,json;d=json.load(sys.stdin);print("pool",d["pool"],"keys",d["api_keys"],"version",d["version"])'
printf 'admin without token -> %s\n' "$(curl -sS -o /dev/null -w '%{http_code}' "http://$GW_ADDR/admin/api/status")"
printf 'console page  -> %s\n' "$(curl -sS -o /dev/null -w '%{http_code}' "http://$GW_ADDR/admin/")"
printf 'console asset -> %s\n' "$(curl -sS -o /dev/null -w '%{http_code}' "http://$GW_ADDR/admin/app.js")"
printf 'metrics       -> '
curl -sS "http://$GW_ADDR/metrics" | grep -c '^gateway_' | tr -d '\n'
printf ' gateway_* series\n'
echo '--- last routing decisions (FR-11.4) ---'
curl -sS -H "Authorization: Bearer $GW_ADMIN_TOKEN" "http://$GW_ADDR/admin/api/requests?limit=3" >"$WORK/requests.json"
python3 - "$WORK/requests.json" <<'PYEOF'
import json, sys
data = json.load(open(sys.argv[1]))
for r in data["requests"][:3]:
    attempts = [a["outcome"] for a in r.get("attempts", [])]
    print("  {:9} {:8} -> {:24} score={:.3f} key={} attempts={}".format(
        r["protocol"], r["requested_model"], r.get("chosen_model", "-"),
        r.get("score", 0), r.get("key_id", "-"), attempts))
PYEOF

step "18. shutdown, then the pool is still there on the next run (F5)"
kill "$GW_PID" 2>/dev/null; wait "$GW_PID" 2>/dev/null; GW_PID=
"$BIN/freepool" pool -config "$CFG"

printf '\nlogs and state: %s\n' "$WORK"