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
install -d -m 0755 "$PREFIX/bin" "$PREFIX/deploy"
install -m 0755 "$SRC/bin/gateway" "$PREFIX/bin/gateway"
install -m 0755 "$SRC/bin/mockupstream" "$PREFIX/bin/mockupstream"
install -m 0644 "$SRC/README.md" "$PREFIX/README.md"
# verify.sh 装进 $PREFIX 而不是留在打包的临时目录里。收尾步骤里写着一条能直接敲的
# 验证命令，而那条命令指向 $PREFIX——如果文件不在那里，运维照着敲只会得到
# "command not found"，然后以为是自己漏了步骤。之前就是文档写了
# /opt/llm-api-gateway/deploy/verify.sh 而文件只存在于 ~/deploy/llm-gateway/。
install -m 0755 "$SRC/deploy/verify.sh" "$PREFIX/deploy/verify.sh"
# setkey.sh 同理：它是运维在**换密钥**时要敲的那一条命令，而密钥文件在 /etc 里长期
# 存在、打包目录却是一次性的。之前它只留在 $SRC，而收尾提示让运维去 $SRC 敲。
install -m 0755 "$SRC/deploy/setkey.sh" "$PREFIX/deploy/setkey.sh"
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
# Upstream credentials are NOT here any more: they live encrypted in
# \$STATE_DIR/secrets.json (D23). This file now only carries the admin token.
# Generated for you; rotate it by editing this file and restarting the service.
GW_ADMIN_TOKEN=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
EOF
  chown root:llm-gateway "$CONF_DIR/env"
  chmod 0640 "$CONF_DIR/env"
  echo "    wrote $CONF_DIR/env (admin token generated)"
fi

echo "==> systemd unit"
install -m 0644 "$SRC/deploy/llm-api-gateway.service" "$UNIT"
systemctl daemon-reload
systemctl enable --now llm-api-gateway

echo
echo "installed. next steps:"
echo "  1. store your upstream key (encrypted, not in env):"
echo "       printf '%s' \"\$OPENROUTER_KEY\" | sudo -u llm-gateway $PREFIX/bin/gateway setkey \\"
echo "         -config $STATE_DIR/config.json -source openrouter -name openrouter -value -"
echo "     (or fill it in the console's 抓取源 page after step 4)"
echo "  2. adjust $STATE_DIR/config.json (sources, policy, probe budget)"
echo "  3. systemctl restart llm-api-gateway"
echo "  4. create a client key:  $PREFIX/bin/gateway keys -action create -label first -allow '*:free'"
echo "     (safe to run while the service is up: it picks the key up within a second;"
echo "      state files keep the state directory's ownership even when run via sudo)"
echo "  5. verify everything:   sudo $PREFIX/deploy/verify.sh"
echo
echo "the gateway listens on 127.0.0.1 only. To reach it from your workstation:"
echo "  ssh -N -L 8787:127.0.0.1:8787 <user>@<host>      # then use http://127.0.0.1:8787"