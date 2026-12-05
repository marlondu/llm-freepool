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
if out=$(sudo -u llm-gateway env ${GW_ADMIN_TOKEN:+GW_ADMIN_TOKEN="$GW_ADMIN_TOKEN"} \
    "$BIN" check-config -config "$CONF" -state-dir "$STATE" 2>&1 | grep -v '^time='); then
  pass "check-config" "$(printf '%s' "$out" | tail -1)"
  printf '%s\n' "$out" | grep -E '^(WARN|FAIL)' | sed 's/^/     /' || true
else
  bad "check-config" "see output above"
fi

echo "== upstream credential store =="
if sudo -u llm-gateway test -f "$STATE/secrets.json"; then
  if sudo -u llm-gateway test -f "$STATE/secrets.key"; then
    pass "secret store" "secrets.json + secrets.key present"
  else
    bad "secret store" "secrets.json exists but secrets.key is missing; credentials cannot be decrypted"
  fi
  # The store must never be group/world readable.
  mode=$(sudo stat -c '%a' "$STATE/secrets.json" 2>/dev/null || sudo stat -f '%Lp' "$STATE/secrets.json")
  if [[ "$mode" == "600" ]]; then
    pass "secret perms" "secrets.json is 0600"
  else
    bad "secret perms" "secrets.json is $mode, want 600"
  fi
else
  bad "secret store" "no secrets.json; sources with credentials will report missing"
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
  pass "metrics" "public, $(grep -c '^[a-z]' /tmp/gw-metrics.$$ || true) series"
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
echo "== public endpoint (nginx) =="
# Present only when the reverse proxy is installed. The gateway itself binds
# loopback, so if this section appears the host is reachable from the internet
# and these are the checks that matter most.
if command -v nginx >/dev/null && systemctl is-active --quiet nginx; then
  # Find the public address.
  #
  # Two traps, both hit for real:
  #   - Several echo services are unreachable from some networks (ifconfig.me and
  #     api.ipify.org both failed here), so one hardcoded endpoint is not enough.
  #   - Guessing locally is wrong: on a cloud VM the public address is an EIP
  #     behind NAT, and the only local interface address was a Docker bridge
  #     (172.17.x). Connecting to that "works" — nginx listens on 0.0.0.0 — but
  #     the certificate is issued for the public address, so every check fails
  #     with a confusing name-mismatch. Hence the public-range validation.
  detect_public_ip() {
    local ip
    for svc in https://icanhazip.com https://2ip.io https://ipinfo.io/ip \
               http://checkip.amazonaws.com https://ifconfig.me/ip; do
      ip=$(curl -sS -m 6 "$svc" 2>/dev/null | tr -d '[:space:]' | head -c 45)
      if is_public_ipv4 "$ip"; then
        printf '%s' "$ip"
        return 0
      fi
    done
    return 1
  }

  # Reject anything that is not a routable public IPv4 address.
  is_public_ipv4() {
    local ip=${1:-} o
    [[ "$ip" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] || return 1
    IFS='.' read -r -a octets <<<"$ip"
    for o in "${octets[@]}"; do
      (( o >= 0 && o <= 255 )) || return 1
    done
    (( octets[0] == 10 || octets[0] == 127 || octets[0] == 0 )) && return 1
    (( octets[0] == 172 && octets[1] >= 16 && octets[1] <= 31 )) && return 1
    (( octets[0] == 192 && octets[1] == 168 )) && return 1
    (( octets[0] == 169 && octets[1] == 254 )) && return 1
    (( octets[0] == 100 && octets[1] >= 64 && octets[1] <= 127 )) && return 1
    return 0
  }

  PUBIP=${PUBIP:-$(detect_public_ip || true)}
  if [[ -z "$PUBIP" ]]; then
    bad "public address" "could not determine it; re-run with PUBIP=<address>"
  else
    siteconf=/etc/nginx/sites-available/llm-api-gateway.conf
    tls_on=no
    grep -qE '^\s*listen .*443' "$siteconf" 2>/dev/null && tls_on=yes

    code=$(curl -sS -m 15 -o /dev/null -w '%{http_code}' "http://$PUBIP/healthz" 2>/dev/null || echo 000)
    if [[ "$code" == 200 ]]; then
      pass "http healthz" "http://$PUBIP/healthz -> 200"
    else
      bad "http healthz" "http://$PUBIP/healthz -> HTTP $code"
    fi

    if [[ "$tls_on" == yes ]]; then
      # TLS must verify against the system trust store: a self-signed or expired
      # certificate fails here, which is the condition that breaks every client
      # (Claude Code has no way to skip TLS verification).
      tls=$(curl -sS -m 15 -o /dev/null -w '%{http_code} %{ssl_verify_result}' "https://$PUBIP/healthz" 2>/dev/null || echo "000 1")
      hcode=${tls%% *}; verify=${tls##* }
      if [[ "$hcode" == 200 && "$verify" == 0 ]]; then
        pass "https healthz" "-> 200, certificate trusted"
      else
        bad "https healthz" "-> HTTP $hcode, ssl_verify=$verify (0 = trusted)"
      fi

      # A 6-day IP certificate silently expiring is a full outage, so its
      # remaining life is reported rather than assumed.
      if openssl s_client -connect "$PUBIP:443" -servername "$PUBIP" </dev/null 2>/dev/null \
          | openssl x509 -noout -enddate >/tmp/gw-cert.$$ 2>/dev/null; then
        enddate=$(sed 's/notAfter=//' /tmp/gw-cert.$$)
        days=$(( ( $(date -d "$enddate" +%s 2>/dev/null || echo 0) - $(date +%s) ) / 86400 ))
        if [[ "$days" -gt 1 ]]; then
          pass "certificate" "$days day(s) left (expires $enddate)"
        else
          bad "certificate" "only ${days} day(s) left (expires $enddate) — check the certbot timer"
        fi
      fi
      rm -f /tmp/gw-cert.$$

      # Port 80 must keep answering the ACME challenge, or renewal fails and the
      # short-lived certificate dies on schedule.
      if curl -sS -m 10 -o /dev/null "http://$PUBIP/.well-known/acme-challenge/nonexistent" 2>/dev/null; then
        pass "acme http-01" "port 80 answers the challenge path"
      else
        bad "acme http-01" "port 80 does not answer /.well-known/acme-challenge/: renewal will fail"
      fi
    else
      # No TLS server block: the endpoint is plaintext by choice. Reported, not
      # failed — but never silently, because a credential crosses the wire in
      # cleartext and that deserves to be visible in every verification run.
      note "tls" "not configured: serving plaintext HTTP (client keys cross the wire in the clear)"
    fi

    # Is the admin console published? The expectation is read from a marker in
    # the site config rather than hardcoded here, so flipping the policy is one
    # edit and this check follows it. It also catches the case where the config
    # says one thing and nginx does another.
    want=$(sed -n 's/.*verify: admin-console=\([a-z]*\).*/\1/p' "$siteconf" 2>/dev/null | head -1)
    got=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "http://$PUBIP/admin/" 2>/dev/null || echo 000)
    if [[ -z "$want" ]]; then
      note "admin console" "no marker in the site config; observed HTTP $got"
    elif [[ "$want" == public ]]; then
      if [[ "$got" == 200 ]]; then
        pass "admin console" "public as configured (HTTP $got); protected by GW_ADMIN_TOKEN only"
      else
        bad "admin console" "config says public but /admin/ answered HTTP $got"
      fi
    else
      if [[ "$got" == 403 || "$got" == 401 ]]; then
        pass "admin console" "blocked as configured (HTTP $got)"
      else
        bad "admin console" "config says blocked but /admin/ answered HTTP $got — it is reachable from the internet"
      fi
    fi
  fi
else
  note "public endpoint" "nginx not installed; the gateway is reachable over an SSH tunnel only"
fi

echo
echo "== console assets =="
# The console is a Vue bundle embedded in the binary. Every way it can be silently
# broken leaves `go build` green, the API healthy, and the operator looking at a blank
# page — so these are the checks with the least other coverage, which is why they get
# their own section rather than a line under the public endpoint.
#
# They run against 127.0.0.1 rather than the public address on purpose: this has to
# work on a host with no nginx at all (the SSH-tunnel-only deployment in DEPLOY.md
# §5), and the handler under test is the one the binary ships, not the one a reverse
# proxy chooses to front.
console_index=$(curl -sS -m 10 "$BASE/admin/" 2>/dev/null || true)
if [[ -z "$console_index" ]]; then
  bad "console index" "GET /admin/ returned nothing"
else
  # Content-Type first: a page served as text/plain still renders in some browsers and
  # is a download in others, so "it loads" depends on the browser and cannot be the
  # test.
  ct=$(curl -sS -m 10 -o /dev/null -w '%{content_type}' "$BASE/admin/" 2>/dev/null || echo none)
  case "$ct" in
    text/html*) pass "console index" "HTTP 200, $ct" ;;
    *) bad "console index" "content-type is $ct, want text/html" ;;
  esac
  # Read the header off the response rather than parsing curl's %header_json: that is
  # a JSON object whose keys are lower-cased and whose formatting is not a contract,
  # and a sed expression over it is one refactor away from silently matching nothing
  # (which is exactly what the first version of this check did — it reported
  # "Cache-Control is none" on a response that said no-store in plain sight).
  cc=$(curl -sS -m 10 -D - -o /dev/null "$BASE/admin/" 2>/dev/null \
        | tr -d '\r' | sed -n 's/^[Cc]ache-[Cc]ontrol: *//p' | head -1)
  case "$cc" in
    *no-store*) pass "console caching" "index is no-store" ;;
    *) bad "console caching" "index Cache-Control is '${cc:-none}', want no-store" ;;
  esac

  # Every asset the index names, fetched, with its own content type. The names come
  # from the page rather than from a list here, so a rebuild does not invalidate this
  # and a stale index pointing at a missing file is caught.
  missing=0
  wrongct=0
  checked=0
  for ref in $(printf '%s' "$console_index" \
      | grep -oE '(href|src)="/admin/[^"]+"' | sed 's/.*="\/admin\///; s/"$//' | sort -u); do
    checked=$((checked + 1))
    act=$(curl -sS -m 10 -o /dev/null -w '%{http_code} %{content_type}' "$BASE/admin/$ref" 2>/dev/null || echo "000 none")
    code=${act%% *}
    ctype=${act#* }
    if [[ "$code" != "200" ]]; then
      note "asset $ref" "HTTP $code"
      missing=$((missing + 1))
      continue
    fi
    # The map the handler ships. A .js served as text/plain is blocked by a strict
    # MIME check in some browsers and merely warned about in others, so this is the
    # difference between "works here, broken there" and "works".
    case "$ref:$ctype" in
      *.js:*javascript*) ;;
      *.css:*css*) ;;
      *:*) note "asset $ref" "unexpected content type: $ctype" ; wrongct=$((wrongct + 1)) ;;
    esac
  done
  if [[ $checked -eq 0 ]]; then
    bad "console assets" "the index references no assets — it is not the built SPA"
  elif [[ $missing -eq 0 && $wrongct -eq 0 ]]; then
    pass "console assets" "$checked asset(s) served with the right content type"
  else
    bad "console assets" "$missing missing, $wrongct with a wrong content type"
  fi

  # The favicon is a separate reference that is NOT in index.html on a browser that
  # already cached an older one, and its absence is a 404 on every page load — which
  # shows up in the browser console as an error and in any "no failed requests"
  # check as a defect. So it is checked on its own.
  fic=$(curl -sS -m 10 -o /dev/null -w '%{http_code} %{content_type}' "$BASE/admin/favicon.svg" 2>/dev/null || echo "000 none")
  if [[ "${fic%% *}" == "200" ]]; then
    pass "console favicon" "HTTP 200, ${fic#* }"
  else
    bad "console favicon" "$fic — every page load makes this request"
  fi
fi

# The bundle must be self-contained. A CDN reference would work on this host today and
# break the moment the operator's network, a CSP header, or an air-gapped install
# changed — so it is a hard failure rather than a note.
if printf '%s' "$console_index" | grep -qiE 'cdn\.|unpkg|jsdelivr|googleapis|cdnjs'; then
  bad "console offline" "index.html references a CDN; the console must be self-contained"
else
  pass "console offline" "no external references in index.html"
fi

echo
echo "== accounts =="
# The account directory is the only way in once the token is out of reach, so its
# state is worth a section of its own rather than one more line under "state".
#
# What is deliberately NOT checked here: an actual login attempt with `root/root`.
# It would be the most direct check available, and it is the wrong one — every run
# would add a failure to the throttle counters for (root, 127.0.0.1), and after a
# handful of verifications the operator's own logins from this box would be slowed
# by a check that was supposed to help. The equivalent fact is observable without
# authenticating: an account still flagged must_change_password is one whose
# generated password was never replaced, and that is the only form a known
# credential can take in this build. The `root/root` case itself is refused at
# creation time (account.CheckDefaultPassword), and a hand-edited users.json cannot
# produce a matching hash.
# The counts come from the binary rather than from parsing users.json here. Two
# reasons, both of which have bitten this script before: shell parsing of a file whose
# layout the program is free to change reports zeroes instead of failing, and a second
# implementation of rules the binary already owns is a second thing to keep correct.
if [[ ! -e "$STATE/users.json" ]]; then
  bad "accounts" "users.json is absent; the account system never initialised"
  accounts_reportable=0
elif ! accounts_tsv=$(sudo -u llm-gateway "$BIN" accounts -config "$CONF" \
    -state-dir "$STATE" -tsv 2>&1 |
      awk -F'\t' 'NF == 2 && $1 ~ /^[a-z_]+$/ { print $1 "\t" $2 }'); then
  # awk keeps only "key<TAB>value" lines, so a log line or an error on stderr cannot be
  # mistaken for a count: a log line has no tab at all, and anything that is not
  # exactly two fields is dropped. A run that produced no data lines leaves the checks
  # below to fail rather than pass.
  bad "accounts" "could not read the account directory: $accounts_tsv"
  accounts_reportable=0
else
  accounts_reportable=1
fi

if [[ "$accounts_reportable" == "1" ]]; then
  # Read back by key so a line the command did not print is an empty string the
  # checks below have to notice, rather than a silent zero meaning "no accounts".
  acct() { sed -n "s/^$1\t//p" <<<"$accounts_tsv"; }
  total=$(acct total);     total=${total:-}
  admins=$(acct admins);   admins=${admins:-}
  active=$(acct active);   active=${active:-}
  disabled=$(acct disabled); disabled=${disabled:-}
  pending=$(acct pending); pending=${pending:-}
  names=$(acct names)

  if [[ -z "$total" ]]; then
    bad "account roster" "the accounts command reported no counts; refusing to guess"
  elif [[ "$total" == "0" ]]; then
    bad "account roster" "no accounts exist; the management surface is reachable only by token"
  elif [[ "$admins" == "0" ]]; then
    bad "account roster" "no active administrator among $total account(s); an account-based operator cannot get in at all"
  else
    pass "account roster" "$total account(s), $admins admin, $active active, $disabled disabled"
    [[ -n "$names" ]] && note "" "$names"
  fi

  # The default-credential check, in the only form this build can have it: an account
  # still flagged for a password change is one whose issued password was never
  # replaced, and a printed password that is still in use is a known credential.
  if [[ -z "$pending" ]]; then
    bad "default password" "the accounts command reported no pending count; refusing to pass"
  elif [[ "$pending" != "0" ]]; then
    bad "default password" "$pending account(s) still use the issued password; log in and change it"
  else
    pass "default password" "no account is on its issued password"
  fi
fi

echo
echo "== state =="
for f in pool.json stats.json keys.json budget.json events.jsonl requests.jsonl tasks.jsonl users.json admin-token; do
  if [[ -e "$STATE/$f" ]]; then
    pass "state/$f" "$(stat -c '%a %U:%G' "$STATE/$f")"
  else
    note "state/$f" "absent (created on first use)"
  fi
done
# The hot plane is the request-statistics half of the pool (FR-13.2). A missing
# stats.json is not fatal — the pool still routes — but it means every restart
# resets the call counters and latency percentiles, so it is worth reporting
# rather than passing over.
if [[ -e "$STATE/stats.json" ]] && [[ ! -e "$STATE/pool.json" ]]; then
  bad "state planes" "stats.json exists but pool.json does not"
fi
# The audit stream (FR-13.3, FR-14.11). Two things are checked that a plain
# existence test would miss: that the service account can still write it (an
# unwritable log fails every append with a warning and silently stops recording),
# and that no credential-looking value has been written into it. The second check
# reads the file an operator would read, so it fails on the real artefact.
if [[ -e "$STATE/events.jsonl" ]]; then
  if sudo -u llm-gateway test -w "$STATE/events.jsonl" 2>/dev/null \
     || [[ -w "$STATE/events.jsonl" ]]; then
    pass "events writable" "the service can append to the audit stream"
  else
    bad "events writable" "$STATE/events.jsonl is not writable by llm-gateway: every management write will log 'audit append failed'"
  fi
  if grep -qE '"(body|secret|password|token_value|api_key)"' "$STATE"/events*.jsonl 2>/dev/null; then
    bad "events no secrets" "a body/credential-shaped field appears in the audit stream (FR-10.3)"
  else
    pass "events no secrets" "$(cat "$STATE"/events*.jsonl 2>/dev/null | wc -l) event(s), no body or credential fields"
  fi
fi
# Task run history (FR-13.5, FR-7.6). The failure-count line is the one an
# operator reads: an empty history and a history nobody is writing both look like
# "nothing failed", so the store has to be shown as live.
if [[ -e "$STATE/tasks.jsonl" ]]; then
  if sudo -u llm-gateway test -w "$STATE/tasks.jsonl" 2>/dev/null \
     || [[ -w "$STATE/tasks.jsonl" ]]; then
    # grep -c exits 1 on zero matches ("no failures recorded" is the normal
    # healthy state); under set -o pipefail that would kill the script, so ignore
    # the counting grep's status — its output (one 0 per file) is still produced.
    failed=$( { sudo grep -c '"error":' "$STATE"/tasks*.jsonl 2>/dev/null || true; } \
      | awk -F: '{s+=$NF} END {print s+0}')
    pass "tasks writable" "$failed recorded failure(s) so far; the service can append"
  else
    bad "tasks writable" "$STATE/tasks.jsonl is not writable by llm-gateway: job failures will not be recorded"
  fi
fi
# The request trace (FR-13.4). The same two properties as the audit stream, plus
# the one that matters most for a trace: no request or response content on disk.
if [[ -e "$STATE/requests.jsonl" ]]; then
  if sudo -u llm-gateway test -w "$STATE/requests.jsonl" 2>/dev/null \
     || [[ -w "$STATE/requests.jsonl" ]]; then
    pass "trace writable" "the service can append to the request trace"
  else
    bad "trace writable" "$STATE/requests.jsonl is not writable by llm-gateway: requests will be served but never traced"
  fi
  if grep -qE '"(body|messages|prompt|content|request|response|headers|authorization)"' \
       "$STATE"/requests*.jsonl 2>/dev/null; then
    bad "trace no bodies" "a request/response-shaped field appears in the request trace (FR-10.3)"
  else
    tr_records=$(cat "$STATE"/requests*.jsonl 2>/dev/null | wc -l)
    tr_bytes=$(cat "$STATE"/requests*.jsonl 2>/dev/null | wc -c)
    pass "trace no bodies" "$tr_records record(s), ${tr_bytes} B, no request or response content"
  fi
fi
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
