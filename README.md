# llm-api-gateway

从各 LLM 中转站自动抓取**免费模型**，实测可用性后放入模型池，并对外提供
**OpenAI 兼容**的统一入口，默认路由到**最新的可用免费模型** —— 免去手动切换模型。

- 语言/运行时：**Go 1.27+**，单进程、单二进制、**零第三方依赖**
- 状态：**M1 已完成**（多源抓取 → 探测 → 池 → 持久化闭环 + CLI）；
  详见 [`docs/requirements.md`](docs/requirements.md)、[`docs/tech-spike.md`](docs/tech-spike.md)

## 现在能做什么

| 能力 | 状态 |
|---|---|
| 抓取中转站目录、按规则判定"免费"并留证据（R1–R5） | ✅ |
| 多源配置、每源独立密钥与请求速率上限、多 key 轮换 | ✅ |
| 分级探测 L0（元数据）/ L1（端点统计，**不耗配额**）/ L2（最小对话请求） | ✅ |
| 探测配额预算守卫（免费档 50 请求/日，探测不能把额度吃光） | ✅ |
| 状态机：candidate → available → degraded → quarantined，指数退避 + 连续成功恢复 | ✅ |
| 池持久化（原子写 + 时间戳备份 + 损坏回退） | ✅ |
| 自动周期任务（抓取 / 探测 / 落盘）+ 手动触发 | ✅ |
| OpenAI 兼容 `POST /v1/chat/completions`（SSE 真流式）、`GET /v1/models` | ✅ |
| 首字节前故障转移（429/5xx/超时换模型），网关侧网络故障不惩罚模型 | ✅ |
| 请求能力门控：缺 tools / 视觉 / JSON / 上下文的模型直接不参与 | ✅ |
| 加权打分路由（新近度/成功率/延迟/上下文余量/人工权重，权重可配） | ✅ |
| 模型级 + 源级熔断（半开探测、指数退避、4xx 不计入） | ✅ |
| 请求统计回写（成功率 / p50 / p95 / TTFT） | ✅ |
| 官方 `openai` SDK 兼容性冒烟 | ✅ |
| **Anthropic 兼容** `POST /v1/messages`（含 SSE 事件映射、工具调用） | ✅ |
| **Responses API 兼容** `POST /v1/responses`（流式事件序列、函数调用、usage） | ✅ |
| **协议原生直通优先**：源支持该协议就不翻译，否则自动双向翻译 | ✅ |
| 官方 `anthropic` SDK 兼容性冒烟 | ✅ |
| 官方 `openai` SDK 的 `responses.create()` 兼容性冒烟 | ✅ |
| 网关自身鉴权（`gw-` key）、Web 控制台、容器与 systemd 部署 | ✅ |

## 快速开始

```bash
# 0. 依赖：Go 1.27+（见文末）
#    上游密钥不再从环境变量读：启动后在控制台「抓取源」里填，
#    或用 `gateway setkey -source <id> -name <名字> -value <密钥>`（D23）。

# 1. 生成配置（可手改）
make init                       # -> config.json

# 2. 抓取免费模型（公开端点，不消耗推理额度）
make discover

# 3. 探测可用性（受每日预算限制，消耗少量上游额度）
make probe

# 4. 查看模型池
make pool
make pool ARGS=...              # 或：go run ./cmd/gateway pool -state available -free

# 5. 起服务
make serve                      # 默认 127.0.0.1:8787
```

客户端调用（OpenAI 格式，流式）：

```bash
curl -N -H 'Content-Type: application/json' \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hello"}]}' \
  http://127.0.0.1:8787/v1/chat/completions
```

`auto` 是默认路由策略的名字。控制台「路由策略」里新建的每个策略也是一个合法 `model`：
把上面的 `auto` 换成策略名（如 `vision`）就按那套开关、硬约束与权重选模型。
`GET /v1/models` **只列这些策略名**（`owned_by="gateway"`），不列真实模型——具体用哪个
上游模型由网关在每次请求时决定。需要看原始池用 `GET /admin/api/models` 或 `gateway pool`。

响应头说明实际用了什么：

```
X-Gateway-Model: nex-agi/nex-n2.5-mini:free
X-Gateway-Source: openrouter
X-Gateway-Attempts: 2
X-Request-Id: req_...
```

零上游消耗的端到端演示（本地 mock 中转站，覆盖抓取→探测→池→流式→故障转移→重启恢复）：

```bash
./scripts/demo.sh          # 端到端：抓取→探测→池→路由→流式→故障转移→重启恢复
make sdk-smoke             # 先 make serve；用官方 openai + anthropic SDK 验证兼容性（含 responses）
```

## 命令

```
gateway                起服务（默认命令）
gateway probe -force   忽略调度立即探测
gateway pool -json     池的 JSON 快照
gateway discover       抓取目录并刷新池
gateway probe          探测池中模型、更新状态
gateway pool           列出模型池
gateway events         管理写操作审计流（谁、什么时候、改了什么、结果如何）
gateway requests       检索请求轨迹（按 request_id / 模型 / 状态 / 时间）
gateway tasks          任务运行历史（-failed 查"我不在时有东西坏过吗"）
gateway check-key      查询每源配额（不消耗推理额度）
gateway init           生成示例 config.json
```

常用参数：`-config <path>`、`-state-dir <dir>`、`-json`（结构化输出）、
`probe -force -max N -source <id>`、`serve -discover-on-start -probe-on-start -models a,b`。

## 配置

`config.json`（`gateway init` 生成，`config.example.json` 为参考）：

| 段 | 关键字段 | 说明 |
|---|---|---|
| `state_dir` | | 运行态目录，默认 `state` |
| `server` | `bind`, `port` | 监听地址；可用 `GW_BIND` / `GW_PORT` 覆盖 |
| `sources[]` | `id`, `type`, `base_url`, `api_key`, `enabled`, `rpm_limit`, `protocols`, `free_rules` | 每源一份；`id` **必填**，一个源**一把**密钥（D24）。`api_key` 只是**密钥名**，真正的密钥加密存放在 `<state_dir>/secrets.json`（D23），配置文件与页面都不出现明文。`protocols` 默认 `["openai"]`，`type: openrouter` 默认 `["openai","anthropic"]` |
| `probe` | `enabled`, `daily_l2_limit_per_source`, `concurrency`, `timeout_ms`, `trust_l1`, `levels`, `interval_seconds` | 探测策略与**预算** |
| `policy` | `only_free`, `require_probe_pass`, `max_attempts`, `weights`, `penalties`, `breaker` | 路由策略与打分权重；`require_probe_pass` 默认 true |
| `schedule` | `discover_seconds`, `probe_seconds`, `persist_seconds` | 周期任务间隔 |

配置写错会**拒绝启动**并指出具体问题（不静默重建池）。

## 免费模型判定（R1–R5）

按序求值，白/黑名单优先级最高，每条判定都记录 `free_evidence`：

| 规则 | 条件 |
|---|---|
| R5 | `free_rules.denylist` / `allowlist` 显式指定 |
| **R1** | 模型 id 以 `:free` 结尾（中转站的免费目录变体） |
| **R2** | `pricing.prompt` 与 `pricing.completion` 均为 0 |
| R3 | 每请求价 `pricing.request` 为 0（配合 `deny_nonzero_request_price`） |
| R4 | 名称含 "free"（默认**关闭**，避免误纳付费模型） |

价格字段为空或无法解析时**不视为免费**；`-1`（动态定价）同样不算，避免池被静默放大。
实测 OpenRouter：447 个模型里 25 个免费（R1 命中 22、R2 命中 3）。

## 探测与预算（关键约束）

免费档配额是**账号级共享且很小**（OpenRouter 免费档 20 请求/分、50 请求/日；充值
≥$10 后 1000 请求/日）。因此探测分三级，尽可能不花配额：

| 级别 | 做什么 | 是否耗配额 |
|---|---|---|
| **L0** | 元数据校验（id/上下文/时间戳是否可用） | 否 |
| **L1** | 查询中转站的端点统计（如 `/models/{author}/{slug}/endpoints`），有健康证据即通过 | **否** |
| **L2** | 发一次最小对话请求（`max_tokens=1`，"ping"） | 是，每次 1 次额度 |

- `daily_l2_limit_per_source` 限制每源每日 L2 次数；**默认 10**（可按账号档位调整，
  设为负数表示不限）。预算耗尽时该轮探测自动跳过并报告 `skipped_budget`。
- `trust_l1: true`（默认）允许 L1 证据直接判定可用；设为 false 则一律走 L2。
- 探测优先级（FR-3.2）：从未验证的候选 → 失败且到期的 → 例行复检。
- 单源出现 401/403 或配额耗尽时，该源在**本轮**停止探测，避免继续浪费请求。

## 状态机

```
candidate ──pass──► available ──fail×1──► degraded ──fail×3──► quarantined
    ▲                   ▲                                          │
    │                   └────── 连续 2 次成功 ◄────────────────────┘
    └─ 新发现（不能参与路由，直到探测通过）

429 → degraded + 冷却（读 Retry-After，否则 60s）
401/403 → quarantined + 源级告警
网关侧网络故障（DNS/连接/TLS）→ 只重试与告警，不改变状态、不计失败
```

退避：5m → 15m → 1h → 6h → 24h。`available` 默认每 6 小时复检一次。

## 目录结构

```
cmd/gateway/          服务与 CLI：serve / discover / probe / pool / events / requests / tasks / keys / check-key / init
cmd/mockupstream/     OpenAI 兼容 mock 中转站（零上游消耗演练）
internal/anthropic/   Anthropic Messages 协议的 wire 类型、解析与校验
internal/translate/   OpenAI ↔ Anthropic 双向翻译（请求/响应/SSE/工具调用/错误）
internal/catalog/     目录抓取、免费判定 R1–R5、端点统计、配额查询
internal/config/      config.json 加载、默认值、校验、环境变量覆盖
internal/pool/        池条目、状态机、探测队列排序、快照/恢复
internal/probe/       探测分级、判定、退避、每日预算
internal/upstream/    出站客户端：多 key 轮换、每源速率上限、不转发客户端凭证
internal/gateway/     OpenAI 入口、模型改写、SSE 透传、首字节前重试
internal/sched/       周期任务（互斥 / 手动触发 / 历史）
internal/store/       原子写 + 备份轮转 + 损坏回退
internal/sse/         SSE 编解码（为 Anthropic 翻译预留）
docs/                 需求文档、M0 报告
scripts/demo.sh       端到端演示
scripts/sdk-smoke.py            官方 openai SDK 兼容性冒烟（AT-4/AT-5）
scripts/sdk-smoke-anthropic.py  官方 anthropic SDK 兼容性冒烟
scripts/sdk-smoke-responses.py  官方 openai SDK 的 responses.create() 冒烟（FR-6.11）
```

运行态文件（`state_dir` 下）：

```
state/pool.json        模型池（含健康史、请求统计、熔断状态；原子写，权限 0600）
state/budget.json      每源每日探测计数（UTC 零点重置）
state/backups/         每次覆盖前的带时间戳备份（默认保留 7 份）
```

## Anthropic 兼容入口（FR-6.2 / 6.4 / 6.7）

`POST /v1/messages` 与 OpenAI 入口并存，两个协议共用同一套"抓取→探测→池→打分路由"
逻辑。客户端用 `x-api-key` 鉴权、可带 `anthropic-version`（缺省按 `2023-06-01` 透传）。

**协议选择：能直通则不翻译。**

| 客户端协议 | 源声明 `protocols` | 行为 |
|---|---|---|
| Anthropic | 含 `anthropic` | 原样转发到 `/messages`，只改模型名 —— 零语义损耗，`ping`/未知字段全部保留 |
| Anthropic | 仅 `openai` | 请求 A→O、响应 O→A，含 SSE 事件双向映射 |
| OpenAI | 含 `openai` | 原样转发到 `/chat/completions` |
| OpenAI | 仅 `anthropic` | 请求 O→A、响应 A→O |

包含 `thinking.type=enabled/adaptive` 或历史 thinking 块的请求只走 Anthropic 原生候选，
避免翻译时丢失签名与加密思考块。`POST /v1/messages/count_tokens` 同样只走原生候选，
且源必须显式配置 `"count_tokens": true`（默认 false）；该能力不会从 `protocols` 自动推断。
计数请求不要求 `max_tokens`，只改写模型名并透传上游的精确 `input_tokens`，正常计 RPM 和请求轨迹，
但不扣客户端 Key 的每日推理 Token 额度。`model="auto"` 的实际计数模型见 `X-Gateway-Model`；
需要计数与生成严格使用同一模型时，两者都应使用同一个具名模型。

翻译覆盖的字段（FR-6.5/6.6/6.7）：

- 结构差异：Anthropic 的 `system` 提升为 OpenAI 的 system 消息；Anthropic 把 `tool_result`
  嵌在 user 轮里，OpenAI 需要独立的 `role:"tool"` 消息 → 一条 Anthropic 消息可拆成多条；
  `tool_use` ↔ `tool_calls`（`input` 对象 ↔ JSON 字符串参数）
- 参数差异：`max_tokens`（Anthropic 必填）↔ OpenAI 可选；`stop_sequences` ↔ `stop`；
  `tool_choice` 的 `any` ↔ `required`；`top_k`、`thinking` 等无对应字段的会被**丢弃并记入日志**
- 图像：Anthropic `base64` → OpenAI `data:` URL，反向亦然
- SSE：OpenAI 的松散 delta ↔ Anthropic 的
  `message_start` / `content_block_start` / `content_block_delta` / `content_block_stop` /
  `message_delta` / `message_stop`；工具参数分片映射为 `input_json_delta`
- 用量与停因：`prompt_tokens/completion_tokens` ↔ `input_tokens/output_tokens`；
  `stop/length/tool_calls/content_filter` ↔ `end_turn/max_tokens/tool_use/refusal`
- 错误：Anthropic 客户端收到 Anthropic 错误信封（`invalid_request_error` 等），OpenAI
  客户端收到 OpenAI 信封；流式上游用 `stream_options.include_usage` 索取真实用量

若中转站忽略了 `stream` 标志（有的会），网关会把另一协议的流汇总成单个响应，反之亦然。

## 路由打分（FR-5.1）

默认权重下**新近度是单项最大权重**，但不再是唯一规则：

```
score = 0.35·新近度 + 0.25·成功率 + 0.20·延迟 + 0.10·上下文余量 + 0.10·人工权重
        − 0.50·限流率 − 0.30·近期失败
```

- 硬门控先执行：探测状态（默认仅 available/degraded）、请求所需能力（tools / 视觉 / JSON）、
  上下文长度、熔断器状态、源级错误率；**未验证的模型默认不参与**。
- 固定（pinned）永远最前；客户端显式指定的模型会被提到最前，其余作为故障转移后备。
- 成功率在打分时用拉普拉斯平滑（无记录按 0.5），避免新模型因缺样本被永久压底；
  `gateway pool` 显示的 OK% 是真实比值，便于运维判断。
- 全部系数在 `config.json` 的 `policy.weights` / `policy.penalties` 中调整；
  给出该对象即**整体覆盖**默认值（因此可以把某项设为 0 关闭）。

## 熔断（FR-5.4）

- 模型级：样本数 ≥ `min_samples` 且错误率 ≥ `error_rate` → 打开；冷却 2m→15m 指数退避；
  到期进入半开窗口只放行一批探测，成功即关闭，失败则加倍冷却。
- 请求自身的 4xx（例如某模型不支持某参数）计入 `client_errors`，**不**触发熔断，仍会换模型重试。
- 源级：按各条目标本聚合的错误率避开整个源；但若所有源都不健康，仍保留候选以避免全体不可用。
- 网关侧传输失败（DNS/连接/TLS）不计入任何统计，也不改状态（FR-5.9）。

## Responses API 兼容入口（FR-6.11 / D21）

`POST /v1/responses` 与另外两个入口共用同一套抓取→探测→路由→计费→故障转移，
鉴权同样是 `Authorization: Bearer <gw-key>`。

**一律翻译到 Chat Completions。** 网关不依赖上游的原生 Responses 实现：OpenRouter 的
版本是无状态的（显式 `store:true` 与非空 `previous_response_id` 直接 400），流式事件名也
与 OpenAI 标准不一致，官方 SDK 按标准事件解析会失败。所以：

| 源声明 `protocols` | 行为 |
|---|---|
| 含 `openai` | Responses → Chat Completions，回程 Chat → Responses（含流式事件） |
| 仅 `anthropic` | Responses → Chat → Anthropic，回程逐跳翻回 |

**支持**：`input` 字符串与结构化数组（`message` / `function_call` / `function_call_output` /
`reasoning` 回放）、`instructions`、文本与图片输入、函数工具与 `tool_choice`、
`text.format`（`json_object` / `json_schema`）、`max_output_tokens`、`temperature`、`top_p`、
`metadata`、`parallel_tool_calls`、`stream`。`usage` 用上游真实计数，非流式与
`response.completed` 都带。

**显式 `400` 拒绝**（网关不保存响应、不跑后台任务）：

| 请求 | `code` |
|---|---|
| `previous_response_id` 非空 | `unsupported_previous_response_id` |
| 显式 `store: true`（省略或 `false` 都正常） | `unsupported_store` |
| `background: true` | `unsupported_background` |
| `conversation` / `prompt` | `unsupported_conversation` / `unsupported_prompt` |
| `instructions` 为数组 | `unsupported_instructions` |
| 内置工具（`web_search`、`file_search`、`mcp`…） | `unsupported_tool` |
| `file_id` / `input_file` / `input_audio` | `unsupported_input` |
| 未知 `input[].type` | `unsupported_input_type` |

被拒时错误信息里说明替代做法（例如"每轮把完整历史放在 `input` 里"）。`include`、
`truncation`、`max_tool_calls`、`service_tier`、`safety_identifier` 与 `reasoning` 回放项
被接受但丢弃，并记 debug 日志——翻译路径无法像 chat 直通那样原样转发未知字段。

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8787/v1", api_key="<gw-key>")

# 非流式
resp = client.responses.create(model="auto", input="用一句话介绍你自己")
print(resp.output_text, resp.usage.total_tokens)

# 流式（事件序列由网关按 OpenAI 规范生成）
for event in client.responses.create(model="auto", input="数到三", stream=True):
    if event.type == "response.output_text.delta":
        print(event.delta, end="")
```

## 客户端接入示例

```bash
# OpenAI 风格
curl -N http://127.0.0.1:8787/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}'

# Responses 风格
curl -N http://127.0.0.1:8787/v1/responses \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","stream":true,"input":"hi"}'

# Anthropic 风格（x-api-key 即可，anthropic-version 缺省 2023-06-01）
curl -N http://127.0.0.1:8787/v1/messages \
  -H 'Content-Type: application/json' -H 'x-api-key: anything-for-now' \
  -d '{"model":"auto","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

> 客户端鉴权尚未实现（FR-10 排在 M4）：目前两个入口都不校验客户端 key，请勿把网关
> 暴露到不受信任的网络。

## 支持的中转站

| 源类型 | 抓取形状 | L1（免费端点统计） | 配额自检 | 说明 |
|---|---|---|---|---|
| `openrouter` | OpenRouter 形状（含 `pricing`/`context_length`/`architecture`） | ✅ `/models/{id}/endpoints` | ✅ `GET /key` | 免费判定主要靠 R1（`:free`）与 R2（价格全零） |
| `openai_compatible` | OpenAI 形状 `GET /models` | ❌ | ❌ | 任何 OpenAI 兼容中转站，零代码接入 |
| `anthropic_compatible` | 同上 | ❌ | ❌ | 只声明 Anthropic 协议 |
| `modelscope` | OpenAI 形状但**无价格字段**，且混入非 chat 条目 | ❌ | ❌（目录公开） | 需要 `assume_all_free`（R6）；非 chat 条目自动过滤 |
| `manual` | 手工登记 | ❌ | ❌ | 管理面手动加模型 |

接入新源（含完整的 ModelScope 实测记录与代码改动清单）见
[`docs/SOURCES.md`](docs/SOURCES.md)。

远程服务器的完整部署方案（交叉编译、systemd、验证脚本、故障排查、加固建议）见
[`docs/DEPLOY.md`](docs/DEPLOY.md)。

## 部署

### Docker / Compose

```bash
docker build -t llm-api-gateway:dev .
GW_HOST_PORT=8788 GW_ADMIN_TOKEN=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n') \
  docker compose up -d
```

镜像 37.3MB（alpine + 静态二进制），非 root 运行，`HEALTHCHECK` 打 `/healthz`，
状态落在卷里（`pool.json` / `budget.json` / `keys.json` / `backups/`，权限 0600）。
`docker-compose.yml` 默认连本地 mock 中转站，可零配额演练；接真实上游时删掉
`mockupstream` 服务、把 `container/config.json` 换成你的源即可。

### systemd

```bash
sudo ./deploy/install.sh          # 建用户、装二进制、生成配置与随机管理令牌、启用服务
sudo systemctl status llm-api-gateway
```

安装后：把上游密钥写进 `/etc/llm-api-gateway/env`，按需改
`/etc/llm-api-gateway/config.json`，再 `systemctl restart llm-api-gateway`。
单元带沙箱（`ProtectSystem=strict`、`SystemCallFilter=@system-service`、
`StateDirectory=llm-api-gateway`），`SIGTERM` 时留 30s 落盘。

### 启动前预检

```bash
make check-config     # 校验配置、状态目录可写、源凭据、策略、探测预算、管理令牌
```

有 `FAIL` 就非零退出，可直接当启动门禁；只输出**环境变量名**，不打印密钥。

## 验证

```bash
make test         # 单元测试
make race         # 单元测试（-race）
make demo         # 端到端演示（13 步，本地 mock，零上游配额）
make acceptance   # AT-1~AT-19 验收套件（本地 mock，退出码=失败数）
make loadtest     # NFR-1 压测：直连基线 vs 经网关，输出 p50/p95/p99/TTFT
make sdk-smoke    # 官方 openai + anthropic SDK 冒烟（含 responses.create，先 make serve）
```

实测结果（详见 [`docs/M5.md`](docs/M5.md)）：

| 检查 | 结果 |
|---|---|
| 验收用例 | AT-1~AT-14 **14/14 通过** |
| 非流式附加开销 p50 | **+0.5 ms**（目标 < 15 ms） |
| 流式首字节附加延迟 | **+0.4 ms**（目标 < 50 ms） |
| 100 并发流 | 4 316 req/s、**0 错误**（目标 ≥ 100 并发） |
| 容器 | `healthy`，OpenAI/Anthropic 两条协议均 200，状态跨重启保留 |

## 环境要求

Go 1.27+：

```bash
curl -LO https://go.dev/dl/go1.27.1.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.27.1.linux-amd64.tar.gz
export PATH=$PATH:/usr/local/go/bin     # 建议写入 ~/.bashrc（仅对交互式 shell 生效）
```

## 免责声明

免费模型的可用性、内容策略与合规性由使用者自行判断与承担；本项目不绕过任何上游
ToS 或配额限制，速率上限与探测预算都是为自我约束而设。