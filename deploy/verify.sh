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
CONF=${CONF:-/var/lib/llm-api-gateway/config.json}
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
# Wait for readiness before probing. `systemctl is-active` is not enough: with
# Type=simple systemd reports "active" as soon as the process is exec'd, while
# the gateway only binds the port after discovery has run (a few seconds). A
# verification that starts too early sees connection refused and reports a
# failure that does not exist.
ready=0
for _ in $(seq 1 30); do
  if [[ "$(curl -sS -m 3 -o /dev/null -w '%{http_code}' "$BASE/readyz" 2>/dev/null || echo 000)" == 200 ]]; then
    ready=1
    break
  fi
  sleep 1
done
if [[ $ready -eq 1 ]]; then
  pass "ready" "serving within the wait window"
else
  bad "ready" "never became ready; see the journal (systemctl status / journalctl -u ${UNIT})"
fi

for path in /healthz /readyz; do
  code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$BASE$path" 2>/dev/null || echo 000)
  if [[ "$code" == 200 ]]; then pass "$path" "HTTP $code"; else bad "$path" "HTTP $code"; fi
done

# The build must identify itself consistently wherever it is asked. A /readyz
# that reports a stale or empty version is worse than one that reports none,
# because during an incident its answer looks authoritative — this exact drift
# shipped once (a hardcoded "0.4.0-m4" on a 4a1a20f build) and again as a
# silently missing wiring line.
ready_version=$(curl -sS -m 10 "$BASE/readyz" 2>/dev/null | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')
if [[ -z "$ready_version" ]]; then
  bad "/readyz version" "not reported; the gateway is not identifying its build"
elif [[ "$ready_version" == "$PREFIX/VERSION" ]]; then
  pass "/readyz version" "$ready_version"
else
  note "/readyz version" "$ready_version"
  note "" "VERSION file says: $(cat "$PREFIX/VERSION" 2>/dev/null || echo missing)"
fi
# /metrics must be public (no client key) and must not contain secrets.
# The pattern must match credential *shapes*, not words: an earlier version of
# this check flagged the legitimate metric `gateway_api_keys` (a count of client
# keys) and reported a false alarm.
if curl -sS -m 10 -o /tmp/gw-metrics.$$ "$BASE/metrics" 2>/dev/null; then
  pass "metrics" "public, $(grep -c '^[a-z]' /tmp/gw-metrics.$$) series"
  if grep -qE 'sk-or-v1|sk-or1|sk-ant-|Bearer [A-Za-z0-9_-]{16,}|eyJ[A-Za-z0-9_-]{20,}' /tmp/gw-metrics.$$; then
    bad "metrics" "a credential-looking value appears in /metrics"
    grep -nE 'sk-or-v1|sk-or1|sk-ant-|Bearer [A-Za-z0-9_-]{16,}|eyJ[A-Za-z0-9_-]{20,}' /tmp/gw-metrics.$$ | head -3 | sed 's/^/     /'
  fi
else
  bad "metrics" "not reachable"
fi
rm -f /tmp/gw-metrics.$$

# The console shell is static and intentionally public (it carries no data);
# what must be gated is the admin API behind it. Assert the API, and report the
# shell's status as information rather than a failure.
shell_code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$BASE/admin/" 2>/dev/null || echo 000)
if [[ "$shell_code" == 200 ]]; then
  note "console shell" "/admin/ -> HTTP $shell_code (static page, no data)"
else
  note "console shell" "/admin/ -> HTTP $shell_code"
fi
for p in /admin/api/status /admin/api/models /admin/api/keys /admin/api/sources; do
  code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$BASE$p" 2>/dev/null || echo 000)
  if [[ "$code" == 401 || "$code" == 403 ]]; then
    pass "gated $p" "HTTP $code"
  else
    bad "gated $p" "HTTP $code (expected 401/403)"
  fi
done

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
echo "== config persistence =="
# The admin API persists configuration edits with an atomic write (FR-12.6),
# which needs two things: write access to the config's directory, and that
# directory not being read-only. ProtectSystem=strict can break the second one
# silently — every console edit then fails with "read-only file system" — so
# check it here instead of discovering it from a failed save.
confdir=$(dirname "$CONF")
if sudo -u llm-gateway test -w "$confdir" 2>/dev/null; then
  pass "config dir writable" "$confdir (console edits will persist)"
else
  bad "config dir writable" "$confdir is not writable by the service user: console config edits will fail"
fi
if sudo -u llm-gateway test -w "$CONF" 2>/dev/null; then
  pass "config writable" "$CONF"
else
  note "config writable" "$CONF not directly writable; atomic replace relies on the directory instead"
fi
# And the mirror-image invariant: the secrets directory must NOT be writable by
# the service, or a compromised process could rewrite the upstream key.
secretsdir=$(dirname "$ENVF")
if sudo -u llm-gateway test -w "$secretsdir" 2>/dev/null; then
  bad "secrets read-only" "$secretsdir is writable by the service user: it could replace $ENVF"
else
  pass "secrets read-only" "$secretsdir is not writable by the service user"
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
