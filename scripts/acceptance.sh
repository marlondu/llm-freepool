#!/usr/bin/env bash
# End-to-end acceptance run for AT-1..AT-19 (docs/requirements.md §11).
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

# mock/plain:free is the model that fails, because it is the one `auto` picks
# first while it is still clean: created 9999, the newest free entry, with no
# failure history to penalise it. A failing model that is not the top candidate
# would test nothing — `auto` would choose a healthy entry and succeed on the
# first attempt, so attempts would be 1 and the failover never happened.
#
# Under pinning a request can no longer name a model to force the order, so the
# fixture has to arrange who goes first. See the note on AT-7 for why that also
# constrains when AT-7 may run.
"$BIN/mockupstream" -addr "$MOCK_ADDR" -chunks 3 -delay 60ms -fail-model 'mock/plain:free' \
  >"$WORK/mock.log" 2>&1 &
MOCK_PID=$!
# Wait for the mock, but verify it is *ours* while waiting. Polling /models alone is
# not enough: if the port is already taken by a leftover process, the new mock dies
# on bind, the stray one answers the probe, and the whole suite then runs against a
# fixture with the wrong flags — which surfaces as a handful of unrelated failures
# rather than as "the mock never started". Checking the pid turns that into one
# clear message.
MOCK_UP=0
for _ in $(seq 1 50); do
  if ! kill -0 "$MOCK_PID" 2>/dev/null; then
    echo "mockupstream exited during startup (is $MOCK_ADDR already in use?):" >&2
    cat "$WORK/mock.log" >&2
    exit 1
  fi
  if curl -sf "http://$MOCK_ADDR/models" >/dev/null 2>&1; then MOCK_UP=1; break; fi
  sleep 0.1
done
[[ "$MOCK_UP" == "1" ]] || { echo "mockupstream never became reachable on $MOCK_ADDR" >&2; cat "$WORK/mock.log" >&2; exit 1; }

# Check the pid was not enough: when the port is already taken the stray process can
# answer the very first probe before our own mock has even tried to bind, so the
# liveness check passes and the suite then runs against a fixture with different
# flags. The failure mode is silent — every check either passes vacuously or blames
# an unrelated feature. So assert the fixture's *behaviour* instead: the model this
# suite configured to fail must actually fail. A stray mock has no -fail-model and
# answers 200 here.
FAIL_CODE=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' \
  -d '{"model":"mock/plain:free","messages":[{"role":"user","content":"hi"}]}' \
  "http://$MOCK_ADDR/chat/completions")
if [[ "$FAIL_CODE" != "429" ]]; then
  echo "the server on $MOCK_ADDR is not this suite's fixture: mock/plain:free returned" \
       "$FAIL_CODE, expected 429 (is the port taken by a leftover mockupstream?)" >&2
  cat "$WORK/mock.log" >&2
  exit 1
fi

cat > "$WORK/config.json" <<EOF
{
  "state_dir": "$WORK/state",
  "server": { "bind": "127.0.0.1", "port": 8794 },
  "sources": [{ "id": "mock", "type": "openai_compatible", "base_url": "http://$MOCK_ADDR",
                "protocols": ["openai", "anthropic"], "count_tokens": true, "rpm_limit": 0 }],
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

# AT-7 must run before any other request that uses `auto`, and that placement is
# load-bearing rather than cosmetic. The first 429 a model takes demotes it and
# penalises its score, after which `auto` stops choosing it — so with a permanently
# failing fixture, only the *first* `auto` request in the suite can observe the
# failover. Placed after AT-4/AT-5/AT-6 it would pick a healthy candidate, get 200
# on the first attempt, and assert nothing. This suite is already order-dependent
# (AT-12 counts the tasks AT-9 created), so the constraint is stated here instead of
# being rediscovered as a flaky test.
section "AT-7  failover: a 429 on the first candidate falls through"
# This asks for `auto`, not for the failing model by name. Naming a model now pins
# the request to it (FR-5.10), and a pinned request has one candidate and nothing
# to fail over to — so a test written the old way would be asserting the behaviour
# this change deliberately removed.
curl -sS -D "$WORK/h7" -o "$WORK/b7" -X POST -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/chat/completions"
CODE7=$(awk 'NR==1{print $2}' "$WORK/h7")
ATT=$(grep -i '^x-gateway-attempts:' "$WORK/h7" | tr -d '\r' | cut -d' ' -f2)
[[ "$CODE7" == "200" && "$ATT" -ge 2 ]]
check "AT-7 failover on 429" $? "status=$CODE7 attempts=$ATT"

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

CODE6C=$(curl -sS -D "$WORK/h6c" -o "$WORK/b6c" -w '%{http_code}' -X POST \
  -H "x-api-key: $KEY" -H 'anthropic-version: 2023-06-01' -H 'Content-Type: application/json' \
  -d '{"model":"auto","system":"be terse","messages":[{"role":"user","content":"count this"}]}' \
  "$GW_URL/v1/messages/count_tokens")
COUNT6C=$(python3 -c 'import json;print(json.load(open("'"$WORK"'/b6c"))["input_tokens"])' 2>/dev/null)
MODEL6C=$(grep -i '^x-gateway-model:' "$WORK/h6c" | tr -d '\r' | cut -d' ' -f2)
[[ "$CODE6C" == "200" && "$COUNT6C" -gt 0 && -n "$MODEL6C" ]]
check "AT-6b count_tokens without max" $? "status=$CODE6C input_tokens=$COUNT6C model=$MODEL6C"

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

section "AT-15 a named model is served as named, and a bad one is refused"
# The model the request names must come back in the response header. This is the
# assertion the old behaviour could not make: a substituted model also returned
# 200, so "the client got what it asked for" was never actually checked.
PIN_HDRS="$WORK/h15"
PIN_CODE=$(curl -sS -D "$PIN_HDRS" -o /dev/null -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"mock/beta:free","messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/chat/completions")
PIN_MODEL=$(grep -i '^x-gateway-model:' "$PIN_HDRS" | tr -d '\r' | cut -d' ' -f2)
[[ "$PIN_CODE" == "200" && "$PIN_MODEL" == "mock/beta:free" ]]
check "AT-15a named model is served as named" $? "status=$PIN_CODE model=$PIN_MODEL"

# A name that is not in the pool used to return 200 with an unrelated model. It
# must now be a 404 the client can act on.
GHOST_CODE=$(curl -sS -o "$WORK/b15b" -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"vendor/does-not-exist:free","messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/chat/completions")
GHOST_ERR=$(python3 -c 'import json;print(json.load(open("'"$WORK"'/b15b"))["error"].get("code",""))' 2>/dev/null)
[[ "$GHOST_CODE" == "404" && "$GHOST_ERR" == "unknown_model" ]]
check "AT-15b unknown model is a 404" $? "status=$GHOST_CODE code=$GHOST_ERR"

# The retired virtual names must point at auto rather than read as a typo.
OLD_CODE=$(curl -sS -o "$WORK/b15c" -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"free:newest","messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/chat/completions")
OLD_REPL=$(python3 -c 'import json;print(json.load(open("'"$WORK"'/b15c"))["error"].get("replacement",""))' 2>/dev/null)
[[ "$OLD_CODE" == "503" && "$OLD_REPL" == "auto" ]]
check "AT-15c retired virtual name names its replacement" $? "status=$OLD_CODE replacement=$OLD_REPL"

# A model that exists and is healthy, but cannot do what was asked, must be a 400
# naming the gap. This was the most dangerous shape of the old behaviour: the same
# model answered 200 without tools and 200 with a *different* model when tools were
# requested, so a client got a 200 and then failed at the tool call with nothing to
# connect the two events.
#
# The fixture is mock/alpha:free, which is vision=false. It is deliberately not
# mock/plain:free: that one is the permanently-429 model AT-7 needs, so a request
# that reaches the upstream with it would 502 and the check would be measuring the
# fixture, not the capability rule. The capability check runs before any upstream
# call, which is why a 400 still works for a failing model — but the follow-up
# request below would not.
CAP_CODE=$(curl -sS -o "$WORK/b15d" -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"mock/alpha:free","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:,"}}]}]}' \
  "$GW_URL/v1/chat/completions")
CAP_MISSING=$(python3 -c 'import json;print(",".join(json.load(open("'"$WORK"'/b15d"))["error"].get("missing",[])))' 2>/dev/null)
[[ "$CAP_CODE" == "400" && "$CAP_MISSING" == "vision" ]]
check "AT-15d capability gap is a 400 naming it" $? "status=$CAP_CODE missing=$CAP_MISSING"

# The same model without the requirement must still be served as itself, which is
# what shows the rejection was about the requirement and not about the model.
CAP_HDRS="$WORK/h15e"
PLAIN_CODE=$(curl -sS -D "$CAP_HDRS" -o /dev/null -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"mock/alpha:free","messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/chat/completions")
PLAIN_MODEL=$(grep -i '^x-gateway-model:' "$CAP_HDRS" | tr -d '\r' | cut -d' ' -f2)
[[ "$PLAIN_CODE" == "200" && "$PLAIN_MODEL" == "mock/alpha:free" ]]
check "AT-15e same model without the requirement is served as itself" $? "status=$PLAIN_CODE model=$PLAIN_MODEL"

section "AT-16 a refused request is still visible in the console"
# The pinning errors answer the client but say nothing to the operator unless they
# land in the request trace. This asserts they do: a client stuck on a model the
# gateway will not serve must be findable in 请求追溯, with the reason code.
curl -sS -o /dev/null -X POST -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"vendor/does-not-exist:free","messages":[{"role":"user","content":"hi"}]}' \
  "$GW_URL/v1/chat/completions"
sleep 1
TRACE=$(curl -sS -H "Authorization: Bearer $ADMIN" \
  "$GW_URL/admin/api/requests?since=1h&model=vendor%2Fdoes-not-exist%3Afree&limit=5")
TRACE_ROW=$(printf '%s' "$TRACE" | python3 -c '
import sys,json
d=json.load(sys.stdin)
rs=d.get("requests",[])
if not rs:
    print("no-row"); raise SystemExit
r=rs[0]
print("%s|%s|%s" % (r.get("status"), r.get("unavailable") or "-", r.get("chosen_model") or "-"))
')
TRACE_CODE=$(printf '%s' "$TRACE_ROW" | cut -d'|' -f1)
TRACE_WHY=$(printf '%s' "$TRACE_ROW" | cut -d'|' -f2)
TRACE_CHOSEN=$(printf '%s' "$TRACE_ROW" | cut -d'|' -f3)
[[ "$TRACE_CODE" == "404" && "$TRACE_WHY" == "unknown_model" && "$TRACE_CHOSEN" == "-" ]]
check "AT-16 refused request appears in the trace with its reason" $? "status=$TRACE_CODE unavailable=$TRACE_WHY chosen=$TRACE_CHOSEN"

# AT-19 must run before AT-7. A request that asks for tools cannot be served by
# mock/plain:free, so `auto` resolves to the newest tool-capable model; once AT-7
# has taken its 429 and demoted it, the pool has no tool-capable entry left and
# this section would fail for a reason that has nothing to do with Responses.
section "AT-19 Responses endpoint: non-stream, stream, tools, and refusal"
# FR-6.11: POST /v1/responses is served by translating to chat completions, so
# this exercises the whole chain against the mock — request mapping, the SSE
# event sequence, tool calls and the unsupported-capability envelope.
#
# Every request here names a tool-capable model. A tool request cannot be served
# by mock/plain:free, so `auto` would work only until some other check demotes
# the pool's tool-capable entries; naming the model keeps the assertion about
# Responses rather than about which model happens to be healthy right now.
RESP_MODEL=mock/alpha:free
RESP_CODE=$(curl -sS -o "$WORK/resp.json" -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"'"$RESP_MODEL"'","input":"hi","max_output_tokens":64}' \
  "$GW_URL/v1/responses")
RESP_BODY=$(python3 -c '
import json
try:
    d=json.load(open("'"$WORK"'/resp.json"))
except Exception:
    print("bad-json"); raise SystemExit
if d.get("error"):
    print("error:"+str(d["error"].get("code"))); raise SystemExit
out=d.get("output") or []
kind=out[0].get("type") if out else "none"
text=""
for item in out:
    for part in item.get("content") or []:
        text += part.get("text") or ""
print("%s|%s|%s|%s" % (d.get("object"), d.get("status"), kind, text[:20]))
')
RESP_STREAM=$(curl -sS -N -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"'"$RESP_MODEL"'","input":"count","stream":true}' \
  "$GW_URL/v1/responses" | python3 -c '
import sys, json
names=[]; seqs=[]; text=""
for line in sys.stdin:
    line=line.strip()
    if not line.startswith("data: "):
        continue
    payload=line[6:]
    try:
        d=json.loads(payload)
    except Exception:
        continue
    names.append(d.get("type"))
    if "sequence_number" in d:
        seqs.append(d["sequence_number"])
    if d.get("type")=="response.output_text.delta":
        text += d.get("delta") or ""
ordered = names == sorted(names, key=lambda _: 0) and seqs == sorted(seqs) and seqs == list(range(len(seqs)))
print("%s|%s|%s|%s" % ("ok" if names and names[0]=="response.created" else "bad-start",
                      "ok" if names and names[-1]=="response.completed" else "bad-end",
                      "ok" if ordered else "bad-order",
                      text[:20]))
')
RESP_REJECT=$(curl -sS -o "$WORK/resp_bad.json" -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"'"$RESP_MODEL"'","input":"hi","previous_response_id":"resp_x"}' \
  "$GW_URL/v1/responses")
RESP_BAD_CODE=$(python3 -c '
import json
d=json.load(open("'"$WORK"'/resp_bad.json"))
print(d.get("error",{}).get("code","-"))
')
RESP_TOOLS=$(curl -sS -o "$WORK/resp_tools.json" -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"'"$RESP_MODEL"'","input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}' \
  "$GW_URL/v1/responses")
# The assistant turn leads and the call follows, matching OpenAI's own shape:
# a client walking output[] by type needs the turn to attach the call to.
RESP_TOOL_KIND=$(RESP_FILE="$WORK/resp_tools.json" python3 -c '
import json, os
d=json.load(open(os.environ["RESP_FILE"]))
out=d.get("output") or []
kinds=[i.get("type") for i in out]
print(",".join(kinds) if kinds else "none")
')
# A named, tool-capable model keeps this check independent of which model scores
# highest after the earlier AT-7 failover reshaped the pool: the gateway refuses
# to serve tools with a model that lacks them, so `auto` alone is not enough.
RESP_PIN_CODE=$(curl -sS -o "$WORK/resp_pin.json" -w '%{http_code}' -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"'"$RESP_MODEL"'","input":"weather?"}' \
  "$GW_URL/v1/responses")
RESP_PIN=$(RESP_FILE="$WORK/resp_pin.json" RESP_MODEL="$RESP_MODEL" python3 -c '
import json, os
try:
    d=json.load(open(os.environ["RESP_FILE"]))
except Exception:
    print("bad-json"); raise SystemExit
kinds=",".join(i.get("type") or "?" for i in (d.get("output") or [])) or "none"
print("%s|%s" % (d.get("model","-"), kinds))
')
[[ "$RESP_PIN_CODE" == "200" && "$RESP_PIN" == "$RESP_MODEL|message" ]]
check "AT-19e Responses serves a named model" $? "status=$RESP_PIN_CODE $RESP_PIN"
[[ "$RESP_CODE" == "200" && "$RESP_BODY" == "response|completed|message|"* ]]
check "AT-19a Responses non-streaming" $? "status=$RESP_CODE $RESP_BODY"
[[ "$RESP_STREAM" == "ok|ok|ok|"* ]]
check "AT-19b Responses streaming sequence" $? "$RESP_STREAM"
[[ "$RESP_REJECT" == "400" && "$RESP_BAD_CODE" == "unsupported_previous_response_id" ]]
check "AT-19c previous_response_id refused" $? "status=$RESP_REJECT code=$RESP_BAD_CODE"
[[ "$RESP_TOOLS" == "200" && "$RESP_TOOL_KIND" == "message,function_call" ]]
check "AT-19d Responses function calling" $? "status=$RESP_TOOLS output=$RESP_TOOL_KIND"

section "summary"
printf 'passed=%d failed=%d skipped=%d\n' "$PASS" "$FAIL" "$SKIP"
if [[ "$FAIL" -gt 0 ]]; then
  printf 'failed checks: %s\n' "${FAILED[*]}"
fi
printf 'logs and state: %s\n' "$WORK"
exit "$FAIL"