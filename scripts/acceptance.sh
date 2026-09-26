#!/usr/bin/env bash
# End-to-end acceptance run for AT-1..AT-14 (docs/requirements.md §11).
#
#   ./scripts/acceptance.sh          # everything against the local mock relay
#
# The script spends no upstream quota: it starts its own mock relay, gateway and
# admin token, on private ports and a private state directory. Exit code is the
# number of failed checks.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

MOCK_ADDR=127.0.0.1:9098
GW_ADDR=127.0.0.1:8794
GW_URL="http://$GW_ADDR"
BIN="$ROOT/bin"
WORK="$ROOT/tmp/acceptance"
ADMIN=acceptance-admin
export PATH="$PATH:/usr/local/go/bin"

rm -rf "$WORK"; mkdir -p "$WORK" "$BIN"
# One build path for every artifact: the scripts used to rebuild with default
# CGO_ENABLED, silently replacing the static binaries that make build produces
# (and therefore changing what a later `make install` would ship).
make build >/dev/null || exit 1

PASS=0; FAIL=0; SKIP=0
declare -a FAILED

cleanup() {
  [[ -n "${GW_PID:-}" ]] && kill "$GW_PID" 2>/dev/null
  [[ -n "${MOCK_PID:-}" ]] && kill "$MOCK_PID" 2>/dev/null
  wait 2>/dev/null
}
trap cleanup EXIT

check() { # check <name> <condition-result> <detail>
  if [[ "$2" == "0" ]]; then
    printf '  PASS  %-34s %s\n' "$1" "$3"
    PASS=$((PASS+1))
  else
    printf '  FAIL  %-34s %s\n' "$1" "$3"
    FAIL=$((FAIL+1))
    FAILED+=("$1")
  fi
}
skip() { printf '  SKIP  %-34s %s\n' "$1" "$2"; SKIP=$((SKIP+1)); }
section() { printf '\n=== %s ===\n' "$1"; }

start_gateway() { # start_gateway <extra flags...>
  GW_ADMIN_TOKEN="$ADMIN" "$BIN/gateway" serve -config "$WORK/config.json" "$@" \
    >"$WORK/gateway.log" 2>&1 &
  GW_PID=$!
  for _ in $(seq 1 80); do
    curl -sf "$GW_URL/healthz" >/dev/null 2>&1 && return 0
    sleep 0.1
  done
  return 1
}

restart_gateway() {
  kill "$GW_PID" 2>/dev/null
  wait "$GW_PID" 2>/dev/null
  start_gateway -discover-on-start -probe-on-start
}

# ---------------------------------------------------------------- fixtures

"$BIN/mockupstream" -addr "$MOCK_ADDR" -chunks 3 -delay 60ms -fail-model 'mock/alpha:free' \
  >"$WORK/mock.log" 2>&1 &
MOCK_PID=$!
for _ in $(seq 1 50); do curl -sf "http://$MOCK_ADDR/models" >/dev/null 2>&1 && break; sleep 0.1; done

cat > "$WORK/config.json" <<EOF
{
  "state_dir": "$WORK/state",
  "server": { "bind": "127.0.0.1", "port": 8794 },
  "sources": [{ "id": "mock", "type": "openai_compatible", "base_url": "http://$MOCK_ADDR",
                "protocols": ["openai", "anthropic"], "rpm_limit": 0 }],
  "probe": { "enabled": true, "daily_l2_limit_per_source": 6, "concurrency": 3 },
  "policy": { "only_free": true, "require_probe_pass": true, "max_attempts": 2 },
  "security": { "require_client_key": true, "admin_token_env": "GW_ADMIN_TOKEN" }
}
EOF

start_gateway -discover-on-start -probe-on-start || { echo "gateway did not start"; cat "$WORK/gateway.log"; exit 1; }
AUTH=(-H "Authorization: Bearer $ADMIN" -H "X-Gateway-CSRF: 1")
KEY=$(curl -sS -X POST "${AUTH[@]}" -H 'Content-Type: application/json' \
        -d '{"label":"acceptance","rpm_limit":0}' "$GW_URL/admin/api/keys" |
      python3 -c 'import sys,json;print(json.load(sys.stdin)["secret"])')

section "AT-1  source self-check reports credentials and quota"
TEST=$(curl -sS -X POST "${AUTH[@]}" -H 'Content-Type: application/json' \
        -d '{"id":"mock"}' "$GW_URL/admin/api/sources/test")
[[ "$(echo "$TEST" | python3 -c 'import sys,json;print(json.load(sys.stdin).get("ok"))')" == "True" ]]
check "AT-1 source test" $? "ok=$(echo "$TEST" | python3 -c 'import sys,json;d=json.load(sys.stdin);print(d.get("ok"),d.get("label"))')"

section "AT-2  discovery records free models with evidence"
POOL=$(curl -sS -H "Authorization: Bearer $ADMIN" "$GW_URL/admin/api/models?scope=all")
COUNT=$(echo "$POOL" | python3 -c 'import sys,json;print(json.load(sys.stdin)["pool_size"])')
EVID=$(echo "$POOL" | python3 -c 'import sys,json;d=json.load(sys.stdin);print(sum(1 for m in d["models"] if m["free_evidence"]))')
[[ "$COUNT" -ge 4 && "$EVID" -ge 4 ]]
check "AT-2 discovery + evidence" $? "pool=$COUNT with_evidence=$EVID"

section "AT-3  probing classifies models (budget respected)"
STATES=$(curl -sS -H "Authorization: Bearer $ADMIN" "$GW_URL/admin/api/status")
AVAIL=$(echo "$STATES" | python3 -c 'import sys,json;print(json.load(sys.stdin)["pool"].get("available",0))')
DEGRADED=$(echo "$STATES" | python3 -c 'import sys,json;print(json.load(sys.stdin)["pool"].get("degraded",0))')
[[ "$AVAIL" -ge 3 && "$DEGRADED" -ge 1 ]]
check "AT-3 probe verdicts" $? "available=$AVAIL degraded=$DEGRADED"

section "AT-4/AT-5  OpenAI entry: non-streaming and incremental streaming"
RESP=$(curl -sS -D "$WORK/h4" -o "$WORK/b4" -X POST -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' "$GW_URL/v1/chat/completions")
CODE=$(awk 'NR==1{print $2}' "$WORK/h4")
MODEL=$(grep -i '^x-gateway-model:' "$WORK/h4" | tr -d '\r' | cut -d' ' -f2)
[[ "$CODE" == "200" && -n "$MODEL" ]]
check "AT-4 non-stream + model header" $? "status=$CODE model=$MODEL"

curl -sS -N -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/chat/completions" >"$WORK/b5"
CHUNKS=$(grep -c '"chat.completion.chunk"' "$WORK/b5")
DONE=$(grep -c '^data: \[DONE\]' "$WORK/b5")
[[ "$CHUNKS" -ge 2 && "$DONE" -ge 1 ]]
check "AT-5 streaming chunks + [DONE]" $? "chunks=$CHUNKS done=$DONE"

section "AT-6  Anthropic entry: event sequence and tool passthrough"
curl -sS -N -H "x-api-key: $KEY" -H 'anthropic-version: 2023-06-01' -H 'Content-Type: application/json' \
  -d '{"model":"auto","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/messages" >"$WORK/b6"
for ev in message_start content_block_start content_block_delta content_block_stop message_delta message_stop; do
  grep -q "event: $ev" "$WORK/b6" || { FOUND=1; break; }
  FOUND=0
done
[[ "${FOUND:-1}" == "0" ]]
check "AT-6 anthropic SSE sequence" $? "events=$(grep -c '^event:' "$WORK/b6")"

section "AT-7  failover: a 429 on the first candidate falls through"
curl -sS -D "$WORK/h7" -o "$WORK/b7" -X POST -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock/alpha:free","messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/chat/completions"
CODE7=$(awk 'NR==1{print $2}' "$WORK/h7")
ATT=$(grep -i '^x-gateway-attempts:' "$WORK/h7" | tr -d '\r' | cut -d' ' -f2)
[[ "$CODE7" == "200" && "$ATT" -ge 2 ]]
check "AT-7 failover on 429" $? "status=$CODE7 attempts=$ATT"

section "AT-8  no usable model returns a structured error"
EMPTY_CFG="$WORK/empty.json"
python3 - "$WORK/config.json" "$EMPTY_CFG" <<'PY'
import json, sys
cfg = json.load(open(sys.argv[1]))
cfg["state_dir"] = sys.argv[2].replace("empty.json", "state-empty")
cfg["server"]["port"] = 8793
json.dump(cfg, open(sys.argv[2], "w"))
PY
GW_ADMIN_TOKEN="$ADMIN" "$BIN/gateway" serve -config "$EMPTY_CFG" >"$WORK/empty.log" 2>&1 &
EMPTY_PID=$!
for _ in $(seq 1 60); do curl -sf "http://127.0.0.1:8793/healthz" >/dev/null 2>&1 && break; sleep 0.1; done
# The empty instance enforces client keys too, so mint one there first: the
# point of the check is the no_model path, not the auth path.
EMPTY_KEY=$(curl -sS -X POST -H "Authorization: Bearer $ADMIN" -H 'X-Gateway-CSRF: 1' \
  -H 'Content-Type: application/json' -d '{"label":"empty"}' \
  "http://127.0.0.1:8793/admin/api/keys" | python3 -c 'import sys,json;print(json.load(sys.stdin)["secret"])')
ERR=$(curl -sS -X POST -H "Authorization: Bearer $EMPTY_KEY" -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' \
  "http://127.0.0.1:8793/v1/chat/completions")
CODE8=$(echo "$ERR" | python3 -c 'import sys,json;print(json.load(sys.stdin)["error"]["code"])' 2>/dev/null)
kill "$EMPTY_PID" 2>/dev/null
[[ "$CODE8" == "no_model" ]]
check "AT-8 structured no_model error" $? "code=$CODE8"

section "AT-9  scheduled tasks run on demand and keep history"
BEFORE=$(curl -sS -H "Authorization: Bearer $ADMIN" "$GW_URL/admin/api/tasks" |
         python3 -c 'import sys,json;print(len(json.load(sys.stdin)["history"]))')
curl -sS -X POST "${AUTH[@]}" -H 'Content-Type: application/json' -d '{"name":"discover"}' \
  "$GW_URL/admin/api/tasks/run" >/dev/null
AFTER=$(curl -sS -H "Authorization: Bearer $ADMIN" "$GW_URL/admin/api/tasks" |
        python3 -c 'import sys,json;print(len(json.load(sys.stdin)["history"]))')
[[ "$AFTER" -gt "$BEFORE" ]]
check "AT-9 task history grows" $? "before=$BEFORE after=$AFTER"

section "AT-10 console: page loads, login sets a session, writes need CSRF"
PAGE=$(curl -sS -o /dev/null -w '%{http_code}' "$GW_URL/admin/")
LOGIN=$(curl -sS -c "$WORK/cookies" -X POST -H 'X-Gateway-CSRF: 1' -H 'Content-Type: application/json' \
  -d "{\"token\":\"$ADMIN\"}" "$GW_URL/admin/api/login")
SESSION_OK=$(curl -sS -b "$WORK/cookies" -o /dev/null -w '%{http_code}' "$GW_URL/admin/api/status")
NO_CSRF=$(curl -sS -b "$WORK/cookies" -o /dev/null -w '%{http_code}' -X POST \
  -H 'Content-Type: application/json' -d '{"label":"x"}' "$GW_URL/admin/api/keys")
[[ "$PAGE" == "200" && "$SESSION_OK" == "200" && "$NO_CSRF" == "401" ]]
check "AT-10 console + session + CSRF" $? "page=$PAGE session=$SESSION_OK no_csrf=$NO_CSRF"

section "AT-11 exhausting the probe budget does not break serving"
curl -sS -X POST "${AUTH[@]}" -H 'Content-Type: application/json' -d '{"all":true,"force":true}' \
  "$GW_URL/admin/api/models/probe" >"$WORK/budget.json"
BUDGET=$(python3 -c 'import json;print(json.load(open("'"$WORK"'/budget.json")).get("skipped_budget"))')
CODE11=$(curl -sS -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' "$GW_URL/v1/chat/completions")
[[ "$CODE11" == "200" ]]
check "AT-11 serving survives probe budget" $? "skipped_budget=$BUDGET serving=$CODE11"

section "AT-12 pool state survives a restart"
BEFORE12=$(curl -sS -H "Authorization: Bearer $ADMIN" "$GW_URL/admin/api/status" |
           python3 -c 'import sys,json;print(json.load(sys.stdin)["models"])')
restart_gateway
AFTER12=$(curl -sS -H "Authorization: Bearer $ADMIN" "$GW_URL/admin/api/status" |
          python3 -c 'import sys,json;print(json.load(sys.stdin)["models"])')
KEY_REUSED=$(curl -sS -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' "$GW_URL/v1/chat/completions")
[[ "$AFTER12" -ge "$BEFORE12" && "$KEY_REUSED" == "200" ]]
check "AT-12 restart preserves pool" $? "before=$BEFORE12 after=$AFTER12 key_after_restart=$KEY_REUSED"

section "AT-13 no plaintext credential leaks"
LEAK_API=$(curl -sS -H "Authorization: Bearer $ADMIN" "$GW_URL/admin/api/keys" | grep -c "$KEY")
LEAK_LOG=$(grep -c "$KEY" "$WORK/gateway.log")
LEAK_TOKEN=$(curl -sS -H "Authorization: Bearer $ADMIN" "$GW_URL/admin/api/status" | grep -c "$ADMIN")
[[ "$LEAK_API" == "0" && "$LEAK_LOG" == "0" && "$LEAK_TOKEN" == "0" ]]
check "AT-13 no plaintext keys" $? "api=$LEAK_API log=$LEAK_LOG admin=$LEAK_TOKEN"

section "AT-14 health, readiness and Prometheus metrics"
HEALTH=$(curl -sS -o /dev/null -w '%{http_code}' "$GW_URL/healthz")
READY=$(curl -sS "$GW_URL/readyz" | python3 -c 'import sys,json;print(json.load(sys.stdin)["ready"])')
SERIES=$(curl -sS "$GW_URL/metrics" | grep -c '^gateway_')
[[ "$HEALTH" == "200" && "$READY" == "True" && "$SERIES" -ge 10 ]]
check "AT-14 health/ready/metrics" $? "health=$HEALTH ready=$READY series=$SERIES"

section "summary"
printf 'passed=%d failed=%d skipped=%d\n' "$PASS" "$FAIL" "$SKIP"
if [[ "$FAIL" -gt 0 ]]; then
  printf 'failed checks: %s\n' "${FAILED[*]}"
fi
printf 'logs and state: %s\n' "$WORK"
exit "$FAIL"