#!/usr/bin/env bash
# Install the gateway as a systemd service.
#
#   sudo ./deploy/install.sh
#
# Idempotent: re-running upgrades the binary and restarts the unit. Secrets are
# never overwritten once the env file exists.

set -euo pipefail

PREFIX=/opt/llm-api-gateway
CONF_DIR=/etc/llm-api-gateway
STATE_DIR=/var/lib/llm-api-gateway
UNIT=/etc/systemd/system/llm-api-gateway.service
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [[ $EUID -ne 0 ]]; then
  echo "run as root: sudo $0" >&2
  exit 1
fi

if [[ -x "$SRC/bin/gateway" && -x "$SRC/bin/mockupstream" ]]; then
  # Cross-compile path: the target host needs no Go toolchain, only the
  # binaries. They must have been built for this host's GOOS/GOARCH.
  echo "==> using prebuilt binaries from $SRC/bin"
else
  echo "==> building"
  (cd "$SRC" && make build >/dev/null)
fi

echo "==> installing into $PREFIX"
install -d -m 0755 "$PREFIX/bin"
install -m 0755 "$SRC/bin/gateway" "$PREFIX/bin/gateway"
install -m 0755 "$SRC/bin/mockupstream" "$PREFIX/bin/mockupstream"
install -m 0644 "$SRC/README.md" "$PREFIX/README.md"
# Record what is actually deployed, so "which build is this?" is answerable
# with `cat /opt/llm-api-gateway/VERSION` even after the source tree is gone.
"$PREFIX/bin/gateway" version | tee "$PREFIX/VERSION"

echo "==> creating the service user"
if ! id llm-gateway >/dev/null 2>&1; then
  useradd --system --home-dir "$PREFIX" --shell /usr/sbin/nologin llm-gateway
fi

echo "==> configuration"
install -d -m 0750 -o root -g llm-gateway "$CONF_DIR"
install -d -m 0700 -o llm-gateway -g llm-gateway "$STATE_DIR"

# The config lives in the state directory, not next to the secrets.
#
# Why: the unit runs with ProtectSystem=strict, so every path outside
# StateDirectory= is read-only to the process. But the admin API persists
# configuration edits (FR-12.6) via an atomic write, which needs write access to
# the config's own directory. Keeping the config under /etc therefore made every
# console edit fail with "read-only file system" — the two requirements were
# mutually exclusive.
#
# The alternative (grant the service write access to /etc/llm-api-gateway) is
# worse: directory write permission means the service could unlink and recreate
# `env`, which holds the upstream key and the admin token. Here /etc keeps only
# secrets, root-owned and unwritable, while the state directory — already
# writable — holds everything the process legitimately needs to rewrite. As a
# bonus, config edits now get the same backup rotation as the rest of the state.
if [[ ! -f "$STATE_DIR/config.json" ]]; then
  install -m 0600 -o llm-gateway -g llm-gateway "$SRC/config.example.json" "$STATE_DIR/config.json"
  echo "    wrote a starter $STATE_DIR/config.json"
fi

if [[ -f "$CONF_DIR/config.json" ]]; then
  echo "    NOTE: $CONF_DIR/config.json is no longer used (the config now lives in the"
  echo "          state directory). It was left in place; delete it once you are happy."
fi

if [[ ! -f "$CONF_DIR/env" ]]; then
  cat > "$CONF_DIR/env" <<EOF
# Secrets for llm-api-gateway. Mode 0640 root:llm-gateway: readable by the
# service account, writable only by root. Never commit this file.
OPENROUTER_API_KEY=
# Generated for you; rotate it by editing this file and restarting the service.
GW_ADMIN_TOKEN=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
EOF
  chown root:llm-gateway "$CONF_DIR/env"
  chmod 0640 "$CONF_DIR/env"
  echo "    wrote $CONF_DIR/env (fill in OPENROUTER_API_KEY, then restart)"
fi

echo "==> systemd unit"
install -m 0644 "$SRC/deploy/llm-api-gateway.service" "$UNIT"
systemctl daemon-reload
systemctl enable --now llm-api-gateway

echo
echo "installed. next steps:"
echo "  1. put your upstream key in $CONF_DIR/env (edit it, or pipe the key in without"
echo "     putting it on a command line:  printf 'OPENROUTER_API_KEY=%s\n' \"\$KEY\" | sudo bash $SRC/deploy/setkey.sh)"
echo "  2. adjust $STATE_DIR/config.json (sources, policy, probe budget)"
echo "  3. systemctl restart llm-api-gateway"
echo "  4. create a client key:  $PREFIX/bin/gateway keys -action create -label first -allow '*:free'"
echo "     (safe to run while the service is up: it picks the key up within a second;"
echo "      state files keep the state directory's ownership even when run via sudo)"
echo "  5. verify everything:   sudo $SRC/deploy/verify.sh"
echo
echo "the gateway listens on 127.0.0.1 only. To reach it from your workstation:"
echo "  ssh -N -L 8787:127.0.0.1:8787 <user>@<host>      # then use http://127.0.0.1:8787"