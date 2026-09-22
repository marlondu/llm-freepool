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

echo "==> building"
(cd "$SRC" && make build >/dev/null)

echo "==> installing into $PREFIX"
install -d -m 0755 "$PREFIX/bin"
install -m 0755 "$SRC/bin/gateway" "$PREFIX/bin/gateway"
install -m 0755 "$SRC/bin/mockupstream" "$PREFIX/bin/mockupstream"
install -m 0644 "$SRC/README.md" "$PREFIX/README.md"

echo "==> creating the service user"
if ! id llm-gateway >/dev/null 2>&1; then
  useradd --system --home-dir "$PREFIX" --shell /usr/sbin/nologin llm-gateway
fi

echo "==> configuration"
install -d -m 0750 -o root -g llm-gateway "$CONF_DIR"
install -d -m 0700 -o llm-gateway -g llm-gateway "$STATE_DIR"

if [[ ! -f "$CONF_DIR/config.json" ]]; then
  install -m 0640 -o root -g llm-gateway "$SRC/config.example.json" "$CONF_DIR/config.json"
  echo "    wrote a starter $CONF_DIR/config.json"
fi

if [[ ! -f "$CONF_DIR/env" ]]; then
  cat > "$CONF_DIR/env" <<EOF
# Secrets for llm-api-gateway. Keep this file 0600 (it is installed that way).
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
echo "  1. put your upstream key in $CONF_DIR/env"
echo "  2. adjust $CONF_DIR/config.json (sources, policy, probe budget)"
echo "  3. systemctl restart llm-api-gateway"
echo "  4. create a client key:  $PREFIX/bin/gateway keys -action create -label first -allow '*:free'"
echo "     (do this while the service is stopped, or use the console/API: /admin/)"
echo "  5. verify:  systemctl status llm-api-gateway"
echo "              /opt/llm-api-gateway/bin/gateway check-config -config $CONF_DIR/config.json -state-dir $STATE_DIR"
echo "              curl -sS http://127.0.0.1:8787/healthz"