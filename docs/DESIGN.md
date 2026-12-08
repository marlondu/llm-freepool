# 设计说明

本文记录 llm-freepool 的核心机制：免费模型判定、探测与预算、状态机、协议兼容与翻译、
路由打分、熔断。需求编号（FR-x.y）对应 [`requirements.md`](requirements.md)。

## 免费模型判定（R1–R7）

按序求值，白/黑名单优先级最高，每条判定都记录 `free_evidence`：

| 规则 | 条件 |
|---|---|
| R5 | `free_rules.denylist` / `allowlist` 显式指定 |
| **R1** | 模型 id 以 `:free` 结尾（中转站的免费目录变体） |
| **R2** | `pricing.prompt` 与 `pricing.completion` 均为 0 |
| R3 | 每请求价 `pricing.request` 为 0（配合 `deny_nonzero_request_price`） |
| R4 | 名称含 "free"（默认**关闭**，避免误纳付费模型） |
| R6 | `assume_all_free`（目录无价格字段的源，如 ModelScope） |
| R7 | 尺寸门：`min_params_b`（默认 0 = 关闭）过滤已知小模型 |

价格字段为空或无法解析时**不视为免费**；`-1`（动态定价）同样不算，避免池被静默放大。

**R7 尺寸门**（可选，避免免费目录被大量小模型占满探测预算）：
- 参数量估算顺序：`hugging_face_id`（如 `...-120B-A12B-BF16`）→ `id`/`name`（`35B`、
  `8x7B`）→ `description`（“120B total”）。active 参数（`A12B`）和量化标签（`BF16`）
  不计入。
- `min_params_b > 0` 时：已知参数 < 阈值 → 丢弃；未知 → 由 `unknown_params_keep`
  决定（默认丢弃，宽松可设为保留）。
- `anonymous_id_patterns`（默认 `stealth/`、`~`、`openrouter/`、`early-access/`）命中即
  绕过尺寸门；`allowlist` 同样绕过。
- discovery 会**对账**：本源已消失、转收费或低于阈值的条目会被删除；`manual.locked`、
  置顶、手工添加（`free_evidence` 为空）的条目豁免（`prune_missing`，默认 true）。

非 chat 条目（输出模态不含 `text`，如音乐生成）在适配器层过滤，不进入池。

## 探测与预算（关键约束）

免费档配额是**账号级共享且很小**（OpenRouter 免费档 20 请求/分、50 请求/日；充值
≥$10 后 1000 请求/日）。因此探测分三级，尽可能不花配额：

| 级别 | 做什么 | 是否耗配额 |
|---|---|---|
| **L0** | 元数据校验（id/上下文/时间戳是否可用） | 否 |
| **L1** | 查询中转站的端点统计（如 `/models/{author}/{slug}/endpoints`），有健康证据即通过 | **否** |
| **L2** | 发一次最小对话请求（`max_tokens=1`，"ping"） | 是，每次 1 次额度 |

- `daily_l2_limit_per_source` 限制每源每日 L2 次数；默认 10，示例配置按“已充值
  $10（1000 请求/日）”把 OpenRouter 设为 200、ModelScope 设为 10（`sources[].probe.daily_l2_limit`
  可逐源覆盖；负数表示不限）。预算耗尽时该轮探测自动跳过并报告 `skipped_budget`。
- `reserve_free_requests`（默认 100）为真实服务保留的账号级免费请求数。对报告
  `free_model_daily_requests` 的源（OpenRouter `GET /key`），探测前读取剩余额度，
  降到 reserve 即只跑免费的 L0/L1，不再消耗额度。
- 探测与真实服务共享 `sources[].rpm_limit` 限速，提升日额度不会突破中转站的每分钟上限。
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

## 协议兼容与翻译

三个入口并存，共用同一套"抓取→探测→池→打分路由"逻辑：

| 入口 | 路径 | 客户端鉴权 |
|---|---|---|
| OpenAI Chat Completions | `POST /v1/chat/completions` | `Authorization: Bearer <gw-key>` |
| Anthropic Messages | `POST /v1/messages`、`POST /v1/messages/count_tokens` | `x-api-key` |
| OpenAI Responses | `POST /v1/responses` | `Authorization: Bearer <gw-key>` |

### 协议选择：能直通则不翻译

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

### Anthropic 翻译覆盖的字段（FR-6.5/6.6/6.7）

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

### Responses API（FR-6.11 / D21）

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
  `freepool pool` 显示的 OK% 是真实比值，便于运维判断。
- 全部系数在 `config.json` 的 `policy.weights` / `policy.penalties` 中调整；
  给出该对象即**整体覆盖**默认值（因此可以把某项设为 0 关闭）。

## 熔断（FR-5.4）

- 模型级：样本数 ≥ `min_samples` 且错误率 ≥ `error_rate` → 打开；冷却 2m→15m 指数退避；
  到期进入半开窗口只放行一批探测，成功即关闭，失败则加倍冷却。
- 请求自身的 4xx（例如某模型不支持某参数）计入 `client_errors`，**不**触发熔断，仍会换模型重试。
- 源级：按各条目标本聚合的错误率避开整个源；但若所有源都不健康，仍保留候选以避免全体不可用。
- 网关侧传输失败（DNS/连接/TLS）不计入任何统计，也不改状态（FR-5.9）。

## 请求能力门控

路由前先按本次请求的实际需要过滤候选：需要 `tools` 的模型必须声明支持工具调用、需要视觉的
必须有图像输入、需要 JSON 输出的必须支持 `response_format`。缺能力的模型直接不参与打分，
而不是选中后由上游报错再重试——后者会把一次用户可见的失败变成两次上游调用。