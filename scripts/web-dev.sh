#!/usr/bin/env bash
# Start the gateway and the console dev server together.
#
#   make web-dev        # or: scripts/web-dev.sh
#
# Why this exists: `npm run dev` alone only starts Vite, and every /admin/api
# request it makes then fails with a raw
#
#   http proxy error: /admin/api/session
#   Error: connect ECONNREFUSED 127.0.0.1:8787
#
# which reads like a console bug and is actually a missing backend. The console
# has no data of its own — without the gateway there is nothing to develop
# against, so the two are started together here and cleaned up together.
#
# The gateway runs on a throwaway state directory so a dev session cannot touch
# real state, and with the schedule intervals pushed far out so it does not
# discover or probe on its own. The upstream key is a placeholder: the console
# never calls an upstream, it only reads and writes the management API, so no
# inference quota is spent by working on the frontend.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PORT="${GATEWAY_PORT:-8787}"
STATE_DIR="${WEB_DEV_STATE:-$ROOT/tmp/web-dev}"
LOG="$ROOT/tmp/web-dev/freepool.log"

cd "$ROOT"
mkdir -p "$STATE_DIR" tmp

# The admin surface needs something to log in with. This token is a local
# development value and is printed on purpose: it is not a credential for any
# deployed host, and a developer who has to dig it out of a log to get started
# is a developer who will not start.
DEV_TOKEN="${WEB_DEV_TOKEN:-web-dev-local-token}"

if curl -sf -m 2 "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then
  echo "==> 已有网关在 127.0.0.1:$PORT 上运行，复用它（不会另起一个）"
else
  # 这里的花括号不是装饰：bash 3.2（macOS）会把紧跟其后的多字节字符算进变量名，
  # 于是 "$STATE_DIR，日志" 在 `set -u` 下报 `STATE_DIR<garbage>: unbound variable`。
  echo "==> 启动网关（state 目录 ${STATE_DIR}，日志 ${LOG}）"
  echo "    配置用 $STATE_DIR/config.json 的副本——仓库里的 config.example.json 不会被改"
  # 配置用**副本**，不直接指向 config.example.json。
  #
  # 原因实测过：`-state-dir` 只隔离状态，而**配置文件本身会被网关回写**——改一次策略
  # 就把 config.json 原子写回它被 -config 指到的那个路径，顺带把 state_dir 改成命令行
  # 给的值，并在旁边生成 backups/。所以直接指 config.example.json 的话，在控制台里点
  # 一次「保存」就会污染仓库里的示例配置，并把备份目录丢在仓库根上。
  #
  # 副本放在 state 目录里，所以整个开发会话的可写产物集中在一个可删的目录内。
  DEV_CONFIG="$STATE_DIR/config.json"
  cp "$ROOT/config.example.json" "$DEV_CONFIG"
  # 开发用的占位凭证直接写进加密库：环境变量已不再被读取（D23），
  # 不给的话源会显示"缺密钥"，控制台的抓取/测试按钮点了就报错。
  printf '%s' "dev-placeholder" | "$ROOT/bin/freepool" setkey -config "$DEV_CONFIG" \
    -source openrouter -name openrouter -value - >/dev/null 2>&1 || true
  GW_ADMIN_TOKEN="$DEV_TOKEN" \
    "$ROOT/bin/freepool" serve -config "$DEV_CONFIG" \
    -state-dir "$STATE_DIR" >"$LOG" 2>&1 &
  GW_PID=$!
  # Wait for readiness rather than for the process to exist: with Type=simple the
  # port is not bound until discovery has run, and a dev server that proxies to a
  # closed port produces the same confusing error this script exists to remove.
  ready=0
  for _ in $(seq 1 40); do
    if curl -sf -m 2 "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then ready=1; break; fi
    if ! kill -0 "$GW_PID" 2>/dev/null; then
      echo "网关启动失败，日志末尾：" >&2
      tail -20 "$LOG" >&2
      exit 1
    fi
    sleep 0.5
  done
  if [[ "$ready" != "1" ]]; then
    echo "网关在 20 秒内没有就绪，日志末尾：" >&2
    tail -20 "$LOG" >&2
    kill "$GW_PID" 2>/dev/null || true
    exit 1
  fi
  echo "    就绪。控制台登录用 token: $DEV_TOKEN"
  trap 'kill '"$GW_PID"' 2>/dev/null || true' EXIT INT TERM
fi

if [[ ! -x "$ROOT/bin/freepool" ]]; then
  echo "==> bin/freepool 不存在，先 make build" >&2
  exit 1
fi
if [[ ! -d "$ROOT/web/node_modules" ]]; then
  echo "==> 首次运行，安装前端依赖（需要网络）" >&2
  (cd "$ROOT/web" && npm ci) >&2
fi

echo "==> 启动控制台开发服务器（http://127.0.0.1:5173/admin/）"
echo "    Ctrl-C 退出"
cd "$ROOT/web"
exec npm run dev
