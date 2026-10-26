#!/usr/bin/env bash
# Tests the account section of deploy/verify.sh without touching a real deployment.
#
# The section is exercised by sourcing verify.sh's own functions with a stubbed
# environment, because the alternative — a copy of the parsing logic in a test —
# would be exactly the second implementation this check exists to avoid.
#
#   ./deploy/test-accounts.sh
#
# It is read-only with respect to the repository and writes only to temporary
# directories.

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail=0

# --- a minimal harness mirroring verify.sh's helpers -----------------------

pass() { printf 'ok   %-46s %s\n' "$1" "${2:-}"; }
bad()  { printf 'FAIL %-46s %s\n' "$1" "${2:-}"; fail=1; }

workdir=$(mktemp -d)
trap 'rm -rf "$workdir"' EXIT

# Always build, and build somewhere temporary. Reusing bin/gateway would mean a
# stale binary silently decides what the test measures: the first run of this script
# tested a build from before the accounts command existed, reported seven failures
# that had nothing to do with the checks, and would have looked like a broken test
# rather than a stale artifact.
BIN="$workdir/gateway"
echo "building $BIN"
(cd "$ROOT" && PATH=/usr/local/go/bin:$PATH CGO_ENABLED=0 go build -o "$BIN" ./cmd/gateway) || exit 1

# run_section extracts the "== accounts ==" block from verify.sh and runs it with
# just the helpers it needs. Extracting the real text is the point: a test that
# retyped the checks would keep passing after the script changed.
run_accounts_section() {
  local state="$1" conf="$2" bin="$3"
  (
    # shellcheck disable=SC1090
    eval "$(sed -n '/^pass() {/,/^note() {/p;/^note() /p' "$ROOT/deploy/verify.sh")"
    fail=0
    STATE="$state"; CONF="$conf"; BIN="$bin"
    # The block calls `sudo -u llm-gateway "$BIN" ...`. There is no llm-gateway user
    # here and this test is not necessarily root, so the stub drops the -u pair and
    # runs the command as whoever is running the test. A stub that forwarded the
    # arguments unchanged would exec "-u" and fail, which looks like a broken check.
    sudo() {
      if [[ "${1:-}" == "-u" ]]; then
        shift 2
      fi
      "$@"
    }
    eval "$(sed -n '/^echo "== accounts =="/,/^echo "== state =="/p' "$ROOT/deploy/verify.sh" |
             sed '1d;$d')"
    # The section's own failures are recorded in `fail` by bad().
    return "$fail"
  )
}

# make_state builds a state directory with the given accounts.
# Each spec is "name:role:status:pending".
make_state() {
  local dir="$1"; shift
  mkdir -p "$dir"
  local json='{"schema_version":1,"saved_at":"2026-01-01T00:00:00Z","users":['
  local first=1
  for spec in "$@"; do
    IFS=: read -r name role status pending <<<"$spec"
    [[ $first -eq 0 ]] && json+=','
    first=0
    json+="{\"id\":\"usr_${name}\",\"username\":\"${name}\",\"role\":\"${role}\","
    json+="\"status\":\"${status}\",\"created_at\":\"2026-01-01T00:00:00Z\","
    json+="\"password_hash\":\"x\",\"session_epoch\":0,\"must_change_password\":${pending}}"
  done
  json+=']}'
  printf '%s' "$json" > "$dir/users.json"
  chmod 600 "$dir/users.json"
  # A config file the accounts command will accept.
  cat > "$dir/config.json" <<JSON
{"schema_version":${SCHEMA:-1},"state_dir":"$dir","server":{"bind":"127.0.0.1","port":8787},
 "sources":[{"id":"openrouter","name":"OpenRouter","type":"openrouter",
 "base_url":"https://openrouter.ai/api/v1","api_key_env":"OPENROUTER_API_KEY",
 "protocols":["openai"]}]}
JSON
}

# --- the cases -------------------------------------------------------------

# 1. A normal deployment: an administrator that has replaced its issued password.
d="$workdir/normal"; make_state "$d" "root:admin:active:false" "dana:user:active:false"
if out=$(run_accounts_section "$d" "$d/config.json" "$BIN" 2>&1); then
  pass "a normal deployment is green" "$(printf '%s' "$out" | grep -c '^OK') OK line(s)"
else
  bad "a normal deployment is green" "$(printf '%s' "$out" | tr '\n' ';')"
fi
if printf '%s' "$out" | grep -q 'account roster.*1 admin'; then
  pass "roster is reported" "1 account, 1 admin"
else
  bad "roster is reported" "$(printf '%s' "$out" | grep -A1 'account roster' | tr '\n' ';')"
fi
if printf '%s' "$out" | grep -q 'default password.*no account is on its issued'; then
  pass "issued-password check passes"
else
  bad "issued-password check passes" "$(printf '%s' "$out" | grep 'default password')"
fi

# 2. The acceptance criterion: an account still on the password it was issued.
d="$workdir/default-pw"; make_state "$d" "root:admin:active:true"
if out=$(run_accounts_section "$d" "$d/config.json" "$BIN" 2>&1); then
  bad "an issued password is still in use" "the section passed; it must FAIL"
else
  pass "an issued password is still in use" "the section failed as required"
fi
if printf '%s' "$out" | grep -q 'FAIL default password'; then
  pass "the failure names the check" "default password"
else
  bad "the failure names the check" "$(printf '%s' "$out" | tr '\n' ';')"
fi

# 3. No administrator at all: nobody can log in by account.
d="$workdir/no-admin"; make_state "$d" "dana:user:active:false"
if out=$(run_accounts_section "$d" "$d/config.json" "$BIN" 2>&1); then
  bad "no active administrator" "the section passed; it must FAIL"
else
  pass "no active administrator" "the section failed as required"
fi
if printf '%s' "$out" | grep -q 'no active administrator'; then
  pass "the message says what is wrong"
else
  bad "the message says what is wrong" "$(printf '%s' "$out" | tr '\n' ';')"
fi

# 4. A disabled administrator is not an administrator.
d="$workdir/disabled-admin"; make_state "$d" "root:admin:disabled:false" "dana:user:active:false"
if run_accounts_section "$d" "$d/config.json" "$BIN" >/dev/null 2>&1; then
  bad "a disabled administrator does not count" "the section passed; it must FAIL"
else
  pass "a disabled administrator does not count" "the section failed as required"
fi

# 5. No accounts at all.
d="$workdir/empty"; mkdir -p "$d"
cp "$workdir/normal/config.json" "$d/config.json"
sed -i "s|$workdir/normal|$d|" "$d/config.json"
if run_accounts_section "$d" "$d/config.json" "$BIN" >/dev/null 2>&1; then
  bad "an empty directory" "the section passed; it must FAIL"
else
  pass "an empty directory" "the section failed as required"
fi

# 6. users.json missing entirely.
d="$workdir/missing"; mkdir -p "$d"
cp "$workdir/normal/config.json" "$d/config.json"
sed -i "s|$workdir/normal|$d|" "$d/config.json"
if out=$(run_accounts_section "$d" "$d/config.json" "$BIN" 2>&1); then
  bad "a missing users.json" "the section passed; it must FAIL"
else
  pass "a missing users.json" "$(printf '%s' "$out" | grep 'FAIL' | tr -d '\n')"
fi

# 7. The section must not print anything credential-shaped.
d="$workdir/leak"; make_state "$d" "root:admin:active:true" "dana:user:active:false"
out=$(run_accounts_section "$d" "$d/config.json" "$BIN" 2>&1)
if printf '%s' "$out" | grep -qiE 'pbkdf2|salt|passphrase|"hash"'; then
  bad "no credential material is printed" "$(printf '%s' "$out" | tr '\n' ';')"
else
  pass "no credential material is printed"
fi

# --- summary ---------------------------------------------------------------

echo
if [[ "$fail" -eq 0 ]]; then
  echo "verify-accounts: all checks passed"
else
  echo "verify-accounts: failures above"
fi
exit "$fail"
