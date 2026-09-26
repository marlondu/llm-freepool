#!/usr/bin/env bash
# Post-install verification for llm-api-gateway.
#
#   sudo ./deploy/verify.sh
#
# Why this script exists: the systemd unit reads secrets from
# /etc/llm-api-gateway/env, but a shell invocation of the CLI does not. Running
# `check-config` by hand after an install therefore reports "no credential is
# set" and "GW_ADMIN_TOKEN is unset" even when the service is fully configured —
# a false alarm that sends an operator chasing a problem that does not exist.
# This script loads the same env file the unit uses, so its output matches what
# the service actually sees.
#
# It is read-only: it starts nothing, stops nothing, and changes no state beyond
# the upstream requests a probe cycle makes (which the probe budget bounds).

set -euo pipefail

PREFIX=${PREFIX:-/opt/llm-api-gateway}
CONF=${CONF:-/etc/llm-api-gateway/config.json}
STATE=${STATE:-/var/lib/llm-api-gateway}
ENVF=${ENVF:-/etc/llm-api-gateway/env}
UNIT=${UNIT:-llm-api-gateway.service}
BIN="$PREFIX/bin/gateway"
PORT=${PORT:-8787}
BASE="http://127.0.0.1:$PORT"

fail=0
pass() { printf 'OK   %-22s %s\n' "$1" "${2:-}"; }
bad()  { printf 'FAIL %-22s %s\n' "$1" "${2:-}"; fail=1; }
note() { printf '     %-22s %s\n' "$1" "${2:-}"; }

# Load the same secrets the unit loads, without ever printing them.
if [[ -f "$ENVF" ]]; then
  set -a
  # shellcheck disable=SC1090
  . "$ENVF"
  set +a
fi

echo "== build identity =="
if ver=$("$BIN" version 2>&1); then
  pass "version" "$ver"
  note "" "$PREFIX/VERSION records the deployed build"
else
  bad "version" "$ver"
fi

echo
echo "== service =="
state=$(systemctl is-active "$UNIT" 2>/dev/null || echo unknown)
if [[ "$state" == active ]]; then pass "systemd" "$UNIT is $state"; else bad "systemd" "$UNIT is $state"; fi
if systemctl is-enabled "$UNIT" >/dev/null 2>&1; then
  pass "boot" "enabled: starts on boot"
else
  bad "boot" "not enabled; it will not survive a reboot"
fi
if systemctl is-failed "$UNIT" >/dev/null 2>&1; then
  bad "failed-unit" "systemctl reports the unit as failed"
fi

echo
echo "== configuration =="
if out=$(sudo -u llm-gateway env ${OPENROUTER_API_KEY:+OPENROUTER_API_KEY="$OPENROUTER_API_KEY"} \
    ${GW_ADMIN_TOKEN:+GW_ADMIN_TOKEN="$GW_ADMIN_TOKEN"} \
    "$BIN" check-config -config "$CONF" -state-dir "$STATE" 2>&1 | grep -v '^time='); then
  pass "check-config" "$(printf '%s' "$out" | tail -1)"
  printf '%s\n' "$out" | grep -E '^(WARN|FAIL)' | sed 's/^/     /' || true
else
  bad "check-config" "see output above"
fi

echo
echo "== upstream (no inference quota spent) =="
if out=$("$BIN" check-key -config "$CONF" 2>&1 | grep -v '^time='); then
  pass "check-key" ""
  printf '%s\n' "$out" | sed 's/^/     /'
else
  bad "check-key" "no source responded"
fi

echo
echo "== http surface =="
for path in /healthz /readyz; do
  code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$BASE$path" 2>/dev/null || echo 000)
  if [[ "$code" == 200 ]]; then pass "$path" "HTTP $code"; else bad "$path" "HTTP $code"; fi
done
# /metrics must be public (no client key) and must not contain secrets.
if curl -sS -m 10 -o /tmp/gw-metrics.$$ "$BASE/metrics" 2>/dev/null; then
  pass "metrics" "public, $(grep -c '^[a-z]' /tmp/gw-metrics.$$) series"
  if grep -qiE 'sk-or-v1|api_key|authorization' /tmp/gw-metrics.$$; then
    bad "metrics" "a credential-looking value appears in /metrics"
  fi
else
  bad "metrics" "not reachable"
fi
rm -f /tmp/gw-metrics.$$

# /admin/ must refuse anonymous access: the console is gated by GW_ADMIN_TOKEN.
admin_code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$BASE/admin/" 2>/dev/null || echo 000)
if [[ "$admin_code" == 401 || "$admin_code" == 403 ]]; then
  pass "admin gated" "anonymous /admin/ -> HTTP $admin_code"
else
  bad "admin gated" "anonymous /admin/ -> HTTP $admin_code (expected 401/403)"
fi

# Client keys must be required on the API surface.
api_code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' \
  -X POST "$BASE/v1/chat/completions" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' 2>/dev/null || echo 000)
if [[ "$api_code" == 401 ]]; then
  pass "auth required" "unauthenticated request -> HTTP 401"
else
  bad "auth required" "unauthenticated request -> HTTP $api_code (expected 401)"
fi

echo
echo "== state =="
for f in pool.json keys.json budget.json admin-token; do
  if [[ -e "$STATE/$f" ]]; then
    pass "state/$f" "$(stat -c '%a %U:%G' "$STATE/$f")"
  else
    note "state/$f" "absent (created on first use)"
  fi
done
if [[ -d "$STATE" ]]; then
  mode=$(stat -c '%a' "$STATE")
  if [[ "$mode" == 700 ]]; then pass "state perms" "0700"; else bad "state perms" "$mode (want 700)"; fi
fi

echo
echo "== listening sockets =="
ss -ltnp 2>/dev/null | grep -E "gateway|:$PORT" | sed 's/^/     /' || note "ss" "unavailable"

echo
if [[ $fail -eq 0 ]]; then
  echo "verify: all checks passed"
else
  echo "verify: FAILURES above (exit 1)"
fi
exit $fail
