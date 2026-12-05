# 接入真实客户端（选项 B：先实际运行）

本文记录如何把网关接入真实客户端（Claude Code、Cursor / Cline、Continue、官方 SDK）。
打包与容器化（Dockerfile / systemd / 压测报告）留作 M5，这里只做**实际运行验证**。

> 所有命令都带 `-config`，所以先从 `config.example.json` 复制一份：
> ```bash
> cp config.example.json config.json   # 按需修改 sources / security / policy
> ```

---

## 0. 前置条件

| 项 | 说明 |
|---|---|
| Go 工具链 | `/usr/local/go/bin`（`export PATH=$PATH:/usr/local/go/bin`） |
| 上游密钥 | 不再从环境变量读：在控制台「抓取源」里填，或 `printf 'sk-...' \| freepool setkey -source <id> -name <名字> -value -`；值加密存 `<state_dir>/secrets.json`（D23） |
| 管理面令牌 | `export GW_ADMIN_TOKEN="..."`；若不设置，启动时会生成到 `<state_dir>/admin-token`（权限 0600），启动日志会打印路径 |
| 编译 | `make build`（产出 `bin/freepool`、`bin/mockupstream`） |

---

## 1. 启动网关（持续运行）

```bash
export GW_ADMIN_TOKEN="choose-a-long-random-value"

# 上游密钥先写进加密库（只需一次；之后改密钥也在这一步）
printf 'sk-or-v1-...' | ./bin/freepool setkey -config config.json \
  -source openrouter -name openrouter -value -

# 前台运行（调试用）
./bin/freepool serve -config config.json -discover-on-start -probe-on-start

# 后台运行（长期用；M5 会补 systemd 单元）
nohup ./bin/freepool serve -config config.json -discover-on-start -probe-on-start \
      >logs/freepool.log 2>&1 &
disown
```

常用参数：

| 参数 | 作用 |
|---|---|
| `-config <path>` | 配置文件（缺省时若当前目录有 `config.json` 会自动加载） |
| `-bind` / `-port` | 覆盖监听地址（也可用 `GW_BIND` / `GW_PORT` 环境变量） |
| `-discover-on-start` | 启动时抓取一次目录（默认开） |
| `-probe-on-start` | 启动时探测一轮（**会消耗少量上游额度**，默认关） |
| `-state-dir` | 覆盖状态目录（池、预算、密钥都在这里） |

---

## 2. 创建客户端密钥

客户端**必须**带 `gw-` 前缀的密钥（`security.require_client_key` 默认为 `true`）。
密钥原文只在生成时输出一次，之后只显示掩码；落盘只存 SHA-256 哈希。

### 2.1 CLI（适合脚本）

```bash
# 生成：可访问所有免费模型、每分钟 120 次、无每日额度限制
./bin/freepool keys -config config.json \
  -action create -label "claude-code" -allow '*:free' -rpm 120 -daily-tokens 0 -ttl 0

# 输出示例（secret 只出现一次）：
# {"id":"key_7e277b012345","label":"claude-code","secret":"gw-7e277b0..."}

# 查看（无明文）与撤销/停用
./bin/freepool keys -config config.json -action list
./bin/freepool keys -config config.json -action revoke -id key_7e277b012345
./bin/freepool keys -config config.json -action disable -id key_7e277b012345
```

> CLI 写入 `state/keys.json` 后，运行中的进程会在下一个落盘周期（默认 30s）**热加载**，
> 无需重启。若要**立即生效**，用下面的管理 API 创建。

### 2.2 管理 API / 控制台（立即生效）

```bash
curl -sS -X POST http://127.0.0.1:8787/admin/api/keys \
  -H "Authorization: Bearer $GW_ADMIN_TOKEN" \
  -H "X-Gateway-CSRF: 1" \
  -H 'Content-Type: application/json' \
  -d '{"label":"claude-code","model_allowlist":["*:free"],"rpm_limit":120,"daily_token_cap":0}'
```

或在浏览器打开 `http://127.0.0.1:8787/admin/` → 输入 Admin Token 登录 → **API Keys** 屏 →
新建 key → 复制弹窗中的 `secret`（仅此一次）。

---

## 3. 客户端配置

### 3.1 Claude Code / 其他 Anthropic 原生客户端

```bash
export ANTHROPIC_BASE_URL="http://127.0.0.1:8787"
export ANTHROPIC_API_KEY="gw-..."          # 第 2 步生成的密钥
```

请求发往 `<ANTHROPIC_BASE_URL>/v1/messages`。若该源声明的 `protocols` 含 `anthropic`
（`type: openrouter` 默认包含），走**原生直通**：只改模型名，`system`、`tools`、
`ping` 心跳、SSE 事件、未知字段全部原样透传。若源只支持 OpenAI，则自动双向翻译。

### 3.2 Cursor / Cline / Continue（OpenAI 风格）

| 设置项 | 值 |
|---|---|
| Base URL / 端点 | `http://127.0.0.1:8787/v1` |
| API Key | `gw-...` |
| 模型 | `auto`（默认策略：最新可用免费模型），或控制台「路由策略」里任意具名策略（如 `vision`），或池中任意具体 model id。`free` / `free:newest` 已退役，仍会返回 `503 model_name_removed` 并提示改用 `auto` |

### 3.3 官方 SDK

```python
# OpenAI：pip install openai
from openai import OpenAI
c = OpenAI(base_url="http://127.0.0.1:8787/v1", api_key="gw-...")
c.chat.completions.create(model="auto", messages=[{"role": "user", "content": "hi"}], stream=True)

# Anthropic：pip install anthropic
from anthropic import Anthropic
a = Anthropic(base_url="http://127.0.0.1:8787", api_key="gw-...")
with a.messages.stream(model="auto", max_tokens=64,
                       messages=[{"role": "user", "content": "hi"}]) as s:
    for text in s.text_stream:
        print(text, end="")

# Responses（同一个 openai SDK，无需额外依赖）
resp = c.responses.create(model="auto", input="hi")
print(resp.output_text)
```

> `responses.create()` 只支持无状态用法：网关不保存响应，`previous_response_id` 与
> 显式 `store: true` 会被 `400` 拒绝。多轮对话请每轮把完整历史放在 `input` 里。

仓库自带冒烟脚本（会自建一次性密钥，三个协议一起跑）：

```bash
GW_ADMIN_TOKEN=... GATEWAY_URL=http://127.0.0.1:8787 ./scripts/sdk-smoke.sh
```

---

## 4. 接入自检（已实测通过）

```bash
KEY=gw-...   # 第 2 步生成的密钥

# 1) 无密钥必须被拒（两种协议都是 401）
curl -sS -o /dev/null -w '%{http_code}\n' -X POST \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' \
  http://127.0.0.1:8787/v1/chat/completions     # → 401

curl -sS -o /dev/null -w '%{http_code}\n' -X POST \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}' \
  http://127.0.0.1:8787/v1/messages             # → 401

# 2) 带密钥：OpenAI 协议（响应头显示实际模型与尝试次数）
curl -sS -D - -o /dev/null -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' \
  http://127.0.0.1:8787/v1/chat/completions
#   HTTP/1.1 200 OK
#   X-Gateway-Model: <实际使用的模型>
#   X-Gateway-Source: <源 id>
#   X-Gateway-Attempts: 1

# 2b) 带密钥：Responses 协议（同样是 OpenAI 错误信封与 X-Gateway-* 头）
curl -sS -D - -o /dev/null -X POST \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","input":"hi"}' \
  http://127.0.0.1:8787/v1/responses

# 2c) 不支持的能力必须是 400，而不是静默降级
curl -sS -X POST -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"auto","input":"hi","previous_response_id":"resp_x"}' \
  http://127.0.0.1:8787/v1/responses
#   {"error":{"code":"unsupported_previous_response_id", ...}}

# 3) 带密钥：Anthropic 协议（x-api-key）
curl -sS -D - -X POST \
  -H "x-api-key: $KEY" -H 'anthropic-version: 2023-06-01' \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}' \
  http://127.0.0.1:8787/v1/messages
#   event: message_start / content_block_start / content_block_delta / ... / message_stop

# 4) 管理面状态、控制台、指标
curl -sS -H "Authorization: Bearer $GW_ADMIN_TOKEN" -H 'X-Gateway-CSRF: 1' \
  http://127.0.0.1:8787/admin/api/status
curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8787/admin/       # 控制台页面
curl -sS http://127.0.0.1:8787/metrics | grep '^gateway_' | head            # Prometheus 指标

# 5) 请求追溯（查实际路由决策与打分）
curl -sS -H "Authorization: Bearer $GW_ADMIN_TOKEN" \
  'http://127.0.0.1:8787/admin/api/requests?limit=5'
```

以上五组命令在本地实例上实测结果为：`401 / 401 / 200（X-Gateway-Model 正确）/ 200（Anthropic 事件流）/ 控制台 200 / 指标 37 条 series`。

---

## 5. 日常运维要点

| 主题 | 说明 |
|---|---|
| 池与状态 | `state/pool.json`（含状态、健康史、请求统计、熔断）、`state/budget.json`（每源每日探测计数）、`state/keys.json`（客户端密钥哈希）、`state/backups/`（时间戳备份，保留 7 份） |
| 查看池 | `./bin/freepool pool -config config.json`（含 CALLS / OK% / p50 / NEXT PROBE），或控制台「模型池」屏 |
| 手动抓取 / 探测 | `./bin/freepool discover -config config.json`、`./bin/freepool probe -config config.json -force`，或控制台按钮、`POST /admin/api/tasks/run {"name":"discover"}` |
| 上游配额 | `./bin/freepool check-key -config config.json`（**不消耗推理额度**） |
| 探测预算 | `probe.daily_l2_limit_per_source`（默认 10）；L1 端点统计不占额度，只有 L2 真实调用计数 |
| 路由调参 | 控制台「路由策略」屏可改权重/惩罚/熔断阈值/探测开关，保存即写入 `config.json` 并**热生效**（无需重启） |
| 密钥安全 | 客户端密钥只在创建时显示一次；管理面令牌优先级：`GW_ADMIN_TOKEN` 环境变量 > `state/admin-token` 文件；写操作需要 `X-Gateway-CSRF: 1` |

---

## 6. 注意事项

- **不要把端口直接暴露到公网**：默认监听 `127.0.0.1`。需要远程使用时建议通过 SSH 隧道
  （`ssh -L 8787:127.0.0.1:8787 host`）或反向代理加 TLS，并确保 `require_client_key` 为 `true`。
- **免费模型是共享配额**：多个客户端共用同一上游账号时，注意免费档的每日请求上限；
  可用多个 key/多源分摊，或给客户端设置 `daily_token_cap`。
- **上游网络抖动**：网关会把 DNS/连接失败识别为"网关侧故障"，只重试不惩罚模型（FR-5.9），
  因此偶发的首次失败会自动重试，客户端通常无感。
- **Anthropic 客户端注意**：`max_tokens` 是必填字段；缺失时网关按 Anthropic 语义返回 400
  （不是 500），错误信封也是 Anthropic 格式。

---

## 7. 仍未做（M5 前置）

| 项 | 说明 |
|---|---|
| 打包与部署 | Dockerfile、systemd 单元、配置预检命令（`freepool check-config`） |
| 压测与验收 | 并发/吞吐/延迟报告，AT-1~AT-14 的完整自动化验收 |
| 控制台细节 | 完整筛选/分页、图表可视化、任务运行历史完整时间线 |
| 可选 P2 | `budget_tokens` 透传、`thinking` 块透传 |