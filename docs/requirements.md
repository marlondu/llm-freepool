# llm-api-gateway 需求文档

| 项 | 值 |
|---|---|
| 版本 | v0.6（草案） |
| 日期 | 2026-09-22 |
| 状态 | M0–M5 全部完成：语言选型、抓取/探测/池、打分路由/熔断、Anthropic 兼容与协议直通、鉴权/管理面/控制台/指标、打包/预检/压测/验收。剩余项见 §9 M5 与 `docs/M5.md` §7（控制台细节与 P2 协议特性为可选增强） |
| 目标读者 | 项目作者、实现者、验收者 |
| 关联文档 | `README.md`（工程结构与命令）、`docs/tech-spike.md`（M0 验证报告） |

---

## 1. 背景与目标

### 1.1 背景

各家 LLM 中转站（OpenRouter、SiliconFlow、Chutes、Groq、Gemini 等）持续放出**免费模型**，但存在三个现实问题：

1. **免费模型频繁上下架**：新模型上线即免费（推广期），一段时间后转收费或下线；人工维护模型清单成本高。
2. **免费模型质量与可用性参差**：同一个模型在不同中转站的成功率、延迟、限流额度都不同；"能用"必须实测才知道。
3. **客户端切换成本高**：Claude Code / Cline / 各类 SDK 都要求一个固定 `base_url` + 一个固定 `api_key` + 一个模型名，手工切换模型非常麻烦。

OpenRouter 本身提供了 `openrouter/free` 这种"随机挑一个免费模型"的路由，但它**只在单一平台内**生效，无法跨中转站聚合，也不提供"我自己的可用性验证 + 最新优先 + 池化管理 + 可视配置"。

### 1.2 目标（本期要达成的四件事）

| 编号 | 目标 | 对应需求 |
|---|---|---|
| G1 | 从中转站自动抓取免费模型，实测可用性后纳入"可用模型池" | FR-1 ~ FR-4 |
| G2 | 对外提供 OpenAI 兼容 + Anthropic 兼容的 HTTP 入口，把请求路由到池中模型，默认**优先最新的可用免费模型** | FR-5、FR-6 |
| G3 | 抓取/探测由定时任务自动执行，同时支持手动配置与手动触发 | FR-7、FR-8 |
| G4 | 提供 Web 页面配置抓取源与 api_key、手动添加模型，免去手动切换模型的痛苦 | FR-9 |

### 1.3 非目标（本期明确不做）

- N1 不做多租户 / 用户体系（只有单个管理员视角 + 网关 API key）
- N2 不做计费、账单、成本核算（仅供免费模型使用）
- N3 不做高可用集群 / 分布式部署（单进程单机）
- N4 不做模型微调、训练、本地推理
- N5 不做 embeddings / 图像生成 / 语音（除非后续提出，见 Q2）
- N6 不做请求/响应内容的长期存储（只存统计与元数据，不存对话内容）

---

## 2. 术语表

| 术语 | 含义 |
|---|---|
| **源（Source）** | 一个上游中转站接入点：`base_url` + `api_key` + 适配器类型（如 OpenRouter、OpenAI 兼容、Anthropic 兼容） |
| **候选模型（Candidate）** | 从源发现、尚未通过可用性验证的模型 |
| **池条目（Pool Entry）** | 候选模型 + 状态 + 运行时统计；唯一键为 `source_id + model_id` |
| **可用模型池（Pool）** | 所有池条目的集合，按状态（candidate/available/degraded/quarantined/disabled）分类 |
| **探测（Probe）** | 主动向源发起的最小成本请求，用于判定模型可用性 |
| **路由（Route）** | 一次客户端请求 → 选出具体池条目的决策过程 |
| **虚拟模型（Alias）** | 客户端可请求的伪模型名：`auto`（默认路由策略）或配置里任意具名策略名，由该策略解析为真实模型（FR-4.7） |
| **直通（Pass-through）** | 不做协议转换，直接把请求转发给上游（上游原生支持该协议时） |
| **翻译（Translate）** | 在 OpenAI 与 Anthropic 协议之间做请求/响应/SSE 的字段映射 |

---

## 3. 总体架构

### 3.1 组件视图

```
                      ┌──────────────────────────────────────────┐
   客户端              │           llm-api-gateway (单进程)        │
 (OpenAI SDK /        │                                          │
  Anthropic SDK /     │  ┌──────────────┐   ┌─────────────────┐  │
  Claude Code /  …)   │  │ 兼容入口层    │   │  Web 控制台      │  │
        │             │  │ /v1/chat/... │   │ /admin  + 静态页 │  │
        │  Bearer /   │  │ /v1/messages │   └────────┬────────┘  │
        └──x-api-key──┼─▶└──────┬───────┘            │           │
                      │         │                    │ 管理 API   │
                      │  ┌──────▼───────┐   ┌────────▼────────┐  │
                      │  │ 协议转换器    │   │ 配置/密钥管理    │  │
                      │  │ (Translate)  │   └────────┬────────┘  │
                      │  └──────┬───────┘            │           │
                      │         │                    │           │
                      │  ┌──────▼────────────────────▼────────┐  │
                      │  │        路由器 Router               │  │
                      │  │  打分 / 能力匹配 / 熔断 / 故障转移   │  │
                      │  └──────┬─────────────────────┬───────┘  │
                      │         │                     │          │
                      │  ┌──────▼──────┐   ┌──────────▼───────┐  │
                      │  │  模型池      │   │  调度器 Scheduler │  │
                      │  │  Pool Store │   │  抓取/探测/清理    │  │
                      │  └──────┬──────┘   └──────────┬───────┘  │
                      │         │  (状态、统计)        │          │
                      │  ┌──────▼─────────────────────▼───────┐  │
                      │  │  持久化 (JSON 状态 + JSONL 日志)    │  │
                      │  └────────────────────────────────────┘  │
                      │  ┌────────────────────────────────────┐  │
                      │  │ 出站 HTTP 客户端 (TLS / 连接池 / SSE)│  │
                      │  └───────────────┬────────────────────┘  │
                      └──────────────────┼───────────────────────┘
                                         │
                    ┌────────────────────┼────────────────────┐
                    ▼                    ▼                    ▼
              OpenRouter          其他中转站           自定义 OpenAI/
            (目录/免费模型)      (OpenAI 兼容)        Anthropic 端点
```

### 3.2 关键数据流

**A. 发现流（定时）**
`Scheduler → Discovery → Source adapter (GET /api/v1/models) → 免费判定规则 → 归一化 → Pool Store(upsert, 状态=candidate) → 变更事件（新增/移除/转收费）`

**B. 探测流（定时 + 按需，受配额预算约束）**
`Scheduler/手动 → Probe budget 检查 → L1 免费统计查询 → （必要时）L2 最小聊天探测 → 记录结果 → 状态机迁移 → 可用性标记`

**C. 服务流（在线）**
`客户端请求 → 鉴权 → 协议入口解析 → 虚拟模型解析 → Router 打分选池条目 → 出站（直通或翻译）→ 流式/非流式回传 → 统计回写 + 失败时故障转移`

---

## 4. 功能需求

> 约定：每条需求给出编号、描述与**验收要点**。优先级 P0（本期必做）/ P1（本期尽力）/ P2（后续）。

### FR-1 抓取源管理

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-1.1 | 支持多源配置，每源一个适配器类型：`openrouter`（内置，含免费判定与配额查询）、`openai_compatible`（通用 `/v1/models` + `/v1/chat/completions`）、`anthropic_compatible`（`/v1/messages`）、`manual`（不自动发现，仅承载手动添加的模型） | P0 |
| FR-1.2 | 源字段：`id`、`name`、`type`、`base_url`、`api_key`（加密存储）、`extra_headers`（如 `HTTP-Referer`、`X-Title`）、`enabled`、`weight`（人工优先级权重）、`timeout_ms`、`max_concurrency`、`rpm_limit`（网关侧自我限速）、`probe_policy`（覆盖默认探测策略）、`free_rules`（覆盖默认免费判定）、`tier`（`free` / `credited`，影响可用配额推断） | P0 |
| FR-1.3 | 一个源**一把** api_key（同一站点要多账号就建成多个源，各自独立 id 与池条目）；遇到 429/402 由源级熔断与故障转移兜底 | P1 |
| FR-1.4 | 源连通性自检：调用目录端点（或 OpenRouter 的 `GET /api/v1/key`）验证 key 有效并读取剩余配额；在 Web 页面与 CLI 可触发 | P0 |
| FR-1.5 | 源级开关：`enabled=false` 时不再抓取/探测，且其池条目立即退出路由（保留历史数据） | P0 |

**验收要点**：在 Web 页面新增一个 OpenRouter 源 → 点"测试" → 返回 key 有效与剩余额度 → 点"立即抓取" → 看到候选模型数增加。

---

### FR-2 免费模型发现

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-2.1 | 目录拉取：`openrouter` 用 `GET {base_url}/api/v1/models`（公开无需鉴权，但仍带 key 以便个性化结果）；通用源用 `GET {base_url}/v1/models` | P0 |
| FR-2.2 | **免费判定规则**（按序求值，全部可配置，白/黑名单优先级最高）：<br>R1 `id` 以 `:free` 结尾（OpenRouter 的免费 catalog 变体）<br>R2 `pricing.prompt == 0` 且 `pricing.completion == 0`（字符串形式，需容错 `"0"` / `"0.0"` / `0`）<br>R3 `pricing.request == 0`（若字段存在且为 0 亦视为免费）<br>R4 源级 `free_rules` 自定义（如模型名包含 `free`/`-free`、或由源返回的标签判定）<br>R5 显式白名单（强制纳入）/ 黑名单（强制排除）<br>R6 `free_rules.assume_all_free`：整源声明为「免费额度型」（用于目录不含任何价格字段的中转站，如 ModelScope）。R6 是**运维声明**而非推断：denylist 仍然优先，且不改变「探测决定可用性」<br>R7 `free_rules.exclude_id_patterns` + 适配器内置默认：过滤目录中混入的非 chat 条目（embedding/图像/rerank），这类条目入池只会白烧探测预算 | P0 |
| FR-2.3 | 归一化字段：`model_id`、`display_name`、`context_length`、`input_modalities`/`output_modalities`、`supports_tools`、`supports_json_mode`、`supports_reasoning`、`created_at`（上游时间戳）、`free_evidence`（命中哪条规则）、`raw_metadata`（原始片段留档） | P0 |
| FR-2.4 | 去重与合并：跨源的同一模型**独立成池条目**（配额与稳定性不同）；同时提供"逻辑模型分组"（同一 `canonical` 模型在不同源的条目聚合展示，并作为故障转移的候选合并来源） | P1 |
| FR-2.5 | 增量与变更检测：识别"新增模型 / 消失模型 / 元数据变更 / 由免费转为收费"；变更写入事件日志；由免费转收费的条目立即退出池并标记原因 | P0 |
| FR-2.6 | 抓取失败韧性：保留上一份快照，指数退避重试；抓取失败**不得**影响正在服务的路由 | P0 |
| FR-2.7 | 新免费模型通知：Web 控制台显示"N 个新免费模型"角标；可选 webhook 推送 | P2 |

**验收要点**：`openrouter` 源抓取后，候选模型数 > 0，且每个候选都能给出 `free_evidence`（如 `R1: id 以 :free 结尾`）。

---

### FR-3 可用性探测

> ⚠️ **核心约束**：免费档配额是**账号级共享**的（OpenRouter 免费档：20 请求/分钟、50 请求/日；累计充值 > $10 后为 1000 请求/日）。探测会消耗配额，因此探测必须是"预算受控"的，绝不能因为探测把配额用光导致真实请求失败。

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-3.1 | 分级探测：<br>**L0** 元数据校验（无网络）：字段完整性、上下文长度、模态是否可解析<br>**L1** 端点/统计查询（不消耗请求配额）：如 OpenRouter `GET /api/v1/models/{author}/{slug}/endpoints`（含端点可用性与统计）<br>**L2** 最小聊天探测：`max_tokens=1`、单轮 `"ping"`、超时 15s、计 1 次配额<br>**L3** 能力探测：`stream=true` / 工具调用 / JSON 结构化输出 / 视觉（按需、低频、可关闭） | P0（L0-L2）/ P1（L3） |
| FR-3.2 | **探测配额预算守卫**：<br>(a) 每源每日 L2 探测次数上限（默认保守值，可用 `tier` 推断）<br>(b) 优先级顺序：未验证候选 > 最近被路由选中但失败的模型 > 长期未验证的 available 模型 > 其它<br>(c) 读取上游剩余配额（OpenRouter `GET /api/v1/key` 的 `limit_remaining`、响应头 `X-RateLimit-*`）并展示<br>(d) 预算耗尽时自动降级为"被动学习"（仅靠真实请求的成功/失败更新状态） | P0 |
| FR-3.3 | 探测结果结构：`ts`、`level`、`latency_ms`、`http_status`、`upstream_error_code`/`message`、`returned_model`（上游实际服务的模型）、`usage`、`verdict`（`pass` / `fail` / `rate_limited` / `unauthorized` / `quota_exhausted` / `timeout`） | P0 |
| FR-3.4 | 状态机：`candidate → available → degraded → quarantined → disabled`，规则：<br>连续 N 次失败（默认 3）→ `quarantined`；隔离后按 5m/15m/1h/6h/24h 指数退避复探<br>连续 M 次成功（默认 2）→ 恢复 `available`<br>收到 401/403 → 源级 `unauthorized`，暂停该源并告警<br>收到 429 → 该条目 `degraded` + 冷却（读 `Retry-After`，否则默认 60s）<br>人工禁用 → `disabled`（不自动恢复） | P0 |
| FR-3.5 | 调度与并发：探活并发上限（默认 3）、请求抖动（jitter）、同源同刻最多 K 个探测、探测总时长上限 | P0 |
| FR-3.6 | 手动探测：支持单模型 / 单源 / 全池触发；结果即时可见（Web + CLI + 管理 API） | P0 |
| FR-3.7 | 纯被动模式：可全局关闭主动探测（仅依赖真实请求结果），适用于配额极度紧张的账号 | P0 |
| FR-3.8 | 探测历史保留：每个池条目保留最近 20 条探测记录，供 Web 页面图表与排障 | P1 |

**验收要点**：手动触发全池探测 → 50 次探测上限下的行为符合预期（超预算即停止并提示）→ 探测通过的模型状态变为 `available`，失败的进入 `quarantined` 并带原因。

---

### FR-4 模型池

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-4.1 | 池条目主键 `source_id + model_id`，含：基础元数据（FR-2.3）、状态（FR-3.4）、人工字段（`pinned` 置顶 / `locked` 锁定 / `disabled` / `note`）、时间戳（`first_seen`、`last_seen_in_catalog`、`last_success_at`、`last_failure_at`） | P0 |
| FR-4.2 | 运行时统计（滚动窗口）：调用次数、成功次数、成功率、p50/p95 延迟、TTFT、限流次数、连续失败数、最近失败原因（分类枚举） | P0 |
| FR-4.3 | 人工干预：置顶、锁定（禁止被自动淘汰）、禁用、备注、修改人工权重 | P0 |
| FR-4.4 | 淘汰规则：连续隔离超过 N 天（默认 7）→ 归档；源被删除 → 级联归档；归档条目不再参与路由但保留统计 | P1 |
| FR-4.5 | 池快照：导出/导入 JSON（便于备份与迁移），导入支持 merge / replace 两种模式 | P1 |
| FR-4.6 | 对外暴露：`GET /v1/models` 返回**路由策略名**（OpenAI 格式），置于列表最前，`owned_by="gateway"`、`created=0`、带 `description` 说明其解析到的策略。**真实模型不进这个列表**（D22）：客户端只选策略名，具体上游模型由网关决定，避免客户端钉住某个模型绕过"最新免费模型优先"的路由；需要看原始池走管理面 `GET /admin/api/models` 或 `gateway pool` CLI。`?scope=` 仍被接受但忽略（旧客户端不会因此报错）。虚拟模型不属于池，因此池为空时也照常返回（否则新建部署时客户端无可选） | P0 |
| FR-4.7 | **策略名即虚拟模型名**：默认策略叫 `auto`（省略 `model` 字段等价于 `auto`）；配置里每多一个 `policies[]` 条目，`/v1/models` 就多一个可请求的名字，请求该名字即按该策略的开关、硬约束、权重与尝试次数路由。`auto` 不可删除；名字限制为 `^[a-z][a-z0-9_-]{0,31}$`，`free` 保留；不支持改名（先复制再删除，避免静默改名破坏调用方）。每个策略可以有自己的 `only_free` / `require_probe_pass` / `max_attempts` / `weights` / `penalties` / `require_tools` / `require_vision` / `min_context` / `sources` 白名单；熔断与探测是**部署级**设置，只能写在默认策略上。`/admin/api/policy` 保留为 `PUT /admin/api/policies/auto` 的兼容别名。<br>**历史**：`free` / `free:newest` 曾与 `auto` 并列，但三者在代码里返回**完全相同的候选集**——"仅免费"的过滤来自配置 `Policy.OnlyFree`，从来不是来自请求里的模型名。收敛之后，这两个名字**不静默路由**，而是返回 `503 model_name_removed` 并带 `replacement="auto"`：客户端没有做错任何事，它需要被告知改名，而不是收到"无此模型"（那读起来像拼写错误）。<br>**未知名字不走这里**：既不是策略名也不是池中具体模型的名字，仍按 FR-4.8 的钉住路径返回 `404 unknown_model`；删除一个策略后，仍在用它的客户端会收到这个答案，而不是被悄悄改投 `auto` | P0 |
| FR-4.8 | **具名模型即钉住（严格语义，D21–D27）**：请求一个**具体**模型名时，候选集收窄为"`ModelID` 精确相同"的条目（即同一模型在不同上游），**不包含任何其他模型**。若这些条目无法服务该请求，**返回错误，不回退**——回退到别的模型会让客户端拿到 HTTP 200 却不知道拿到的不是自己要的东西。收窄之后的部分（能力校验、状态门控、熔断、打分、尝试预算）与虚拟路径完全一致。<br>**按 `ModelID` 精确匹配，不认 `Canonical`**：`Canonical` 不出现在 `GET /v1/models` 里，客户端无从发现，且认它会让"同名"变歧义（一个 slug 同时命中 `:free` 与非 `:free` 条目） | P0 |

**验收要点**：`curl /v1/models` 只列出 `available`（或按 scope）的模型；人工置顶的模型在同等条件下优先被选中。

---

### FR-5 路由与故障转移

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-5.1 | **默认策略 `newest_free_first`（"最新的可用免费模型优先"）** 的精确语义：<br>① 硬门控：仅 `available`（可含 `degraded` 作为次选）+ 满足请求能力要求 + 上下文长度足够 + 未在冷却中<br>② 主排序：`created_at` 降序（模型越新越靠前）<br>③ 同批次微调：按成功率、p95 延迟、人工权重调整顺序<br>④ 抖动：在同分档内随机抖动，避免所有请求打同一个模型<br>⑤ **新模型准入门槛**：`created_at` 最新但从未通过 L2 探测、也无任何真实成功记录的模型**不参与**路由（避免"最新但不可用"占位）<br>完整打分：`score = w_new·新近度 + w_success·成功率 + w_latency·延迟分 + w_ctx·上下文适配 + w_manual·人工权重 − p_rate_limit·限流惩罚 − p_recent_fail·近期失败惩罚`。**权重与惩罚项按策略各自保存**（FR-4.7），默认策略 `auto` 就是原先那套值；全部可在控制台调整，保存后即时生效 | P0 |
| FR-5.2 | 请求级约束解析：所需能力（工具调用 / 视觉 / JSON / 最小上下文 / 最小 `max_tokens`）、用户显式指定的模型、`stream` 与否；不满足的池条目直接排除。策略还可以带一组**硬约束**（`require_tools` / `require_vision` / `min_context` / `sources` 白名单），它们只在请求的要求之上**追加**，不能放宽请求——例如请求要视觉时，策略不能靠"不要求视觉"把它放进候选。<br>**排除的后果按路径而不同**：虚拟路径排除后从全池继续选；钉住路径（FR-4.8）排除后**报错**，因为该条目正是客户端点名要的那个 | P0 |
| FR-5.3 | 故障转移（单请求内最多 R 次重试，默认 2）：<br>429 → 该条目冷却 + 换条目（同源换 key 优先）<br>5xx / 超时 / 连接失败 → 换条目<br>401 / 403 → 标记源密钥失效 + 告警 + 换条目<br>400 → 请求本身问题，**不重试**（但可换一次模型，因为不同模型支持参数不同，需记录）<br>**本条只作用于虚拟路径**：钉住路径（FR-4.8）没有"换一次模型"可选，候选集只有同一个模型的不同上游。**已知偏差**：实现里 4xx 仍会换候选重试，与本条的"不重试"不符（本次未修，AT-15 只覆盖钉住路径） | P0 |
| FR-5.4 | 熔断：模型级 + 源级滑动窗口（错误率阈值 + 最小样本数）；打开后进入半开状态定时放行探测请求 | P1 |
| FR-5.5 | 可观测的路由结果：响应头返回实际使用的模型 `X-Gateway-Model`、`X-Gateway-Source`、`X-Gateway-Attempts`、以及网关请求 id | P0 |
| FR-5.6 | 流式重试边界：**在向客户端输出首个字节之前**允许重试；一旦已开始输出内容则不再重试，只能以 SSE error 事件终止 | P0 |
| FR-5.7 | 路由决策日志：记录候选集、打分、最终选择、回退链与理由，便于排障 | P0 |
| FR-5.8 | 粘性（可选）：同一会话（按 `X-Session-Id` 或首条消息哈希）优先复用同一模型，减少风格跳变 | P2 |
| FR-5.9 | **网关侧网络故障不计入模型惩罚**：DNS 解析超时、连接失败、TLS 失败等发生在到达上游之前的错误，只做请求内重试与告警，**不**降低该模型的连续失败计数、不触发隔离（依据 M0 实测 F1/F4） | P0 |
| FR-5.10 | **不可用模型的四档错误（取代静默替换）**：钉住路径无法服务时，按"调用方该怎么办"分四档，错误体带机器可读字段（`code` / `param` / `missing` / `states` / `retry_after_seconds` / `replacement`）。分档的理由是这四种情况需要**四种不同的客户端行为**，而此前它们全都是 HTTP 200 + 换一个模型，无法诊断：<br>`404 unknown_model` —— 池里没有这个名字（拼错，或上游已下架）<br>`400 model_lacks_capability` —— 模型在，但不满足本次请求的能力要求（`missing` 列出缺哪些）<br>`409 model_disabled` —— 运维关掉了它，重试无用<br>`503 model_unavailable` —— 隔离中 / 尚未探测，附每源 `state`+`reason` 与 `retry_after_seconds`（含义是"下次探测时间"，**不是**"届时一定可用"）<br>另：`503 model_name_removed`（FR-4.7 退役名，带 `replacement`）<br>**可观测性**：被拒绝的请求**同样要进请求追溯**，带 `unavailable` 原因码，否则控制台无法回答"这个请求为什么失败"——而这正是本条要解决的问题本身。`chosen_model` 与 `candidates` 留空：没有尝试过任何上游，伪造候选列表会让人误以为网关有别的选择而放弃了<br>**不计费**：被拒绝的请求没有到达任何上游，**不消耗 token，因此不给密钥记账**。字节估算会凭空造出一笔用量，而那正是运维用来判断密钥健康度的数字。请求次数与状态码的可见性由追溯与 `/metrics` 承担（503/409 意味着有客户端在反复请求一个用不了的模型，这必须能被看见，只是不该记在账单上） | P0 |

**验收要点**：模拟上游 429/500 → 请求成功回退到另一模型；响应头能看出实际使用的模型与尝试次数；关闭所有可用模型时返回结构化错误而非崩溃。

---

### FR-6 协议兼容层（OpenAI / Anthropic）

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-6.1 | OpenAI 兼容端点：`POST /v1/chat/completions`（含 `stream=true`、`tools`、`tool_choice`、`response_format`、`stop`、`n=1`）、`GET /v1/models`、`GET /v1/models/{id}`；`POST /v1/completions` 为 P2 | P0 |
| FR-6.2 | Anthropic 兼容端点：`POST /v1/messages`（含 `stream=true`、`tools`、`system`）、`POST /v1/messages/count_tokens`（P2 已实现） | P0 |
| FR-6.3 | 鉴权兼容：OpenAI 侧读 `Authorization: Bearer <gw-key>`；Anthropic 侧读 `x-api-key: <gw-key>`，接受并透传 `anthropic-version`（缺省按 `2023-06-01`）与 `anthropic-beta` | P0 |
| FR-6.4 | **翻译策略：原生直通优先**——若上游支持与入站相同的协议（如 OpenRouter 同时提供 `/v1/chat/completions` 与 `/v1/messages`），则**不做字段翻译**，直接改写模型名转发，最大限度避免语义损耗；仅当上游不支持目标协议时才启用翻译器 | P0 |
| FR-6.5 | 请求字段映射（翻译路径）：<br>`messages[role=system]` ↔ Anthropic 顶层 `system`<br>`max_tokens` / `max_completion_tokens` ↔ Anthropic 必填 `max_tokens`（OpenAI 未提供时填默认值，可取 min(1024, 模型上限)）<br>`stop` ↔ `stop_sequences`<br>`top_k`（Anthropic 有、OpenAI 无）→ 丢弃并记 warning<br>`tools[{type:function,function:{name,description,parameters}}]` ↔ `tools[{name,description,input_schema}]`<br>`tool_choice` ↔ Anthropic `tool_choice`（`auto`/`any`/`tool`） | P0 |
| FR-6.6 | 响应字段映射：`choices[0].message.content` ↔ `content[{type:text,text}]`；`tool_calls` ↔ `content[{type:tool_use,id,name,input}]`；`finish_reason`（`stop`/`length`/`tool_calls`）↔ `stop_reason`（`end_turn`/`max_tokens`/`tool_use`）；`usage.prompt_tokens/completion_tokens` ↔ `usage.input_tokens/output_tokens`；补充 Anthropic 要求的 `id`/`type`/`role`/`model` 字段 | P0 |
| FR-6.7 | SSE 事件映射（双向）：<br>OpenAI `data: {choices:[{delta:{content}}]}` ↔ Anthropic `message_start` → `content_block_start` → `content_block_delta{text_delta}` → `content_block_stop` → `message_delta{stop_reason,usage}` → `message_stop`<br>工具调用的流式参数（OpenAI `tool_calls[].function.arguments` 分片）↔ Anthropic `input_json_delta`<br>结束标记：OpenAI `data: [DONE]` ↔ Anthropic `message_stop`<br>心跳：Anthropic `ping` 事件可按需生成 | P0 |
| FR-6.8 | 错误对象映射：OpenAI `{error:{message,type,param,code}}` ↔ Anthropic `{type:"error",error:{type,message}}`，状态码映射（400 `invalid_request_error`、401 `authentication_error`、403 `permission_error`、404 `not_found_error`、413、429 `rate_limit_error`、500 `api_error`、529 `overloaded_error`） | P0 |
| FR-6.9 | 未知字段处理：显式白名单之外的字段**忽略并记录**（不能静默丢弃造成行为差异），控制台可查看"被忽略字段"统计 | P1 |
| FR-6.10 | 兼容性回归：内置一组针对官方 SDK（`openai`、`anthropic` Python SDK）的冒烟用例，覆盖非流式、流式、工具调用三类 | P0 |
| FR-6.11 | **Responses API 兼容端点**：`POST /v1/responses`（含 `stream=true`、`tools`/`tool_choice`、function calling、`instructions`、图片输入、结构化输出）。<br>**一律翻译到 Chat Completions**，不依赖上游原生 Responses（见 D21）：源只支持 Anthropic 时走 `Responses → Chat → Anthropic`。<br>支持：`input` 字符串与结构化数组（`message`/`function_call`/`function_call_output`/`reasoning` 回放）、`instructions`、`max_output_tokens`、`temperature`、`top_p`、`metadata`、`parallel_tool_calls`、`text.format`、工具与工具选择。<br>**显式 `400` 拒绝**（网关无状态存储与后台执行）：`previous_response_id`、显式 `store:true`、`background:true`、`conversation`、`prompt`、`instructions` 为数组、内置工具（`web_search`/`file_search`/`mcp` 等）、`file_id`/`input_file`/`input_audio`、未知 `input[].type`；每项带专属 `code` 与出错字段路径。<br>接受但丢弃并记 debug 日志：`include`、`truncation`、`max_tool_calls`、`service_tier`、`safety_identifier`、`reasoning` 回放项（FR-6.9 在翻译路径上的例外）。<br>流式事件严格按 `response.created` → `response.in_progress` → `response.output_item.added` → `response.content_part.added` → `response.output_text.delta`* → `response.output_text.done` → `response.content_part.done` → `response.output_item.done` → `response.completed`，`sequence_number` 从 0 单调递增，不发 `[DONE]`；工具调用走 `response.function_call_arguments.delta/done`。`response.completed` 与非流式对象都带完整 `usage` 与 SDK `Response` 模型要求的全部字段 | P0 |

**验收要点**：用 `openai` Python SDK 指向本网关完成一次流式对话；用 `anthropic` Python SDK 指向同一网关完成一次流式对话；两者都能看到 `X-Gateway-Model` 显示实际模型。`responses.create()` 的非流式、流式与函数调用见 AT-19。

---

### FR-7 定时任务

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-7.1 | 内置任务：<br>`discover` 目录抓取（默认每 30 分钟）<br>`probe-new` 新候选探测（默认每 10 分钟，受预算约束）<br>`probe-recheck` 陈旧可用模型复检（默认每 6 小时）<br>`quota-reset` 配额窗口刷新（每日 UTC 00:05）<br>`pool-gc` 归档清理（每日）<br>`stats-rollup` 统计聚合（每 5 分钟）<br>`source-health` 源健康检查（每 15 分钟）<br>`backup` 状态备份（每日） | P0 |
| FR-7.2 | 调度表达式可配置（cron 风格，5 段），时区默认 UTC | P0 |
| FR-7.3 | 手动触发（Web / 管理 API / CLI）、暂停/恢复单个任务；同一任务实例互斥（不并发重复执行） | P0 |
| FR-7.4 | 运行记录：开始/结束时间、耗时、结果计数（新增/更新/失败）、错误摘要；保留最近 N 次（默认 100） | P0 |
| FR-7.5 | 失败告警：连续失败 ≥ N 次 → 控制台告警条 + 可选 webhook | P1 |
| FR-7.6 | 启动补跑策略可配（`catch_up: none|latest`，默认 `latest`）；进程重启后调度状态可恢复 | P1 |
| FR-7.7 | 调度器不得阻塞请求处理（后台执行、有内存与并发上限） | P0 |

---

### FR-8 管理 API（`/admin/api/*`）

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-8.1 | 源：列表 / 新增 / 编辑 / 删除 / 启用停用 / 测试连通性 / 立即抓取 | P0 |
| FR-8.2 | 密钥：新增 / 更新 / 删除；**读取时只返回掩码**（如 `sk-…abcd`），永不回显明文 | P0 |
| FR-8.3 | 模型：手动添加（选定源 + 模型 id，或自定义 `base_url` + `api_key` + 模型 id）、批量导入（粘贴 JSON / 逐行 `source_id model_id`）、编辑、锁定/置顶/禁用、立即探测、删除 | P0 |
| FR-8.4 | 池：查询（按状态/源/能力/是否免费过滤、排序、分页）、导出、导入 | P0 |
| FR-8.5 | 别名与策略：别名 CRUD；路由权重与阈值配置；一键切换"最新免费优先"开关 | P0 |
| FR-8.6 | 任务：列表（下次运行时间、上次结果）、立即运行、暂停/恢复、查看历史 | P0 |
| FR-8.7 | 系统：状态（版本、运行时长）、上游配额剩余（按源）、事件日志查询、配置导出/导入 | P1 |
| FR-8.8 | 审计：所有写操作记录（时间、动作、对象、来源 IP） | P1 |

---

### FR-9 Web 控制台

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-9.1 | 页面清单：<br>**Dashboard**：池概览（各状态数量）、当前生效策略、各源配额剩余、最近告警、最近请求统计<br>**源管理**：源列表 + 新增/编辑表单（含 api_key 输入，仅写入）、测试与抓取按钮<br>**模型池**：表格（模型、源、状态、免费证据、上下文、成功率、延迟、最近探测），支持筛选/排序/批量操作（探测、禁用、置顶）<br>**探测历史**：单模型探测记录与结果详情<br>**路由策略**：权重与阈值调节、别名管理、最新优先开关<br>**任务与日志**：任务列表、运行历史、事件日志<br>**设置**：Admin 凭据、网关 API key 管理、备份/导入导出 | P0 |
| FR-9.2 | 交互形态：**无构建步骤的静态页面**（原生 HTML/CSS/JS + `fetch`），由网关自身托管，避免引入 Node 工具链；页面在移动端可用 | P0 |
| FR-9.3 | 实时性：默认 5s 轮询刷新关键指标；如有条件用 SSE 推送（探测完成、请求统计） | P1 |
| FR-9.4 | 手动添加模型向导：按源列出可搜索的目录模型，也支持完全自定义（任意 base_url + key + model id）；添加后立即给出探测结果 | P0 |
| FR-9.5 | 登录：Admin Token 或用户名/密码 → 会话 Cookie（HMAC 签名）；未登录访问 `/admin` 一律 401/重定向 | P0 |
| FR-9.6 | 危险操作二次确认（删除源、禁用全部模型、清空池） | P1 |
| FR-9.7 | 一键操作：立即抓取、立即探测全池、导出配置 | P0 |

**验收要点**：仅用浏览器即可完成：新增源 → 填 api_key → 立即抓取 → 看到候选 → 探测 → 看到 `available` → 手动添加一个自定义模型 → 在 Dashboard 看到池状态变化。

---

### FR-10 鉴权、密钥与安全

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-10.1 | 网关自身 API key：`gw-` 前缀；存储仅保留 SHA-256 哈希与前缀；支持每个 key 的模型白名单、RPM 限制、每日 token 上限、过期时间、启用状态 | P0 |
| FR-10.2 | 上游 api_key **加密存储**在状态目录（`secrets.json`，AES-256-GCM，密钥文件 `secrets.key` 分离存放，均 0600）；配置文件只写密钥**名字**（`sources[].api_key`，一个源一把，D24）；页面只显示掩码；**不再从环境变量读取**（D23）。旧配置的 `api_key_env` 变量名会被当作密钥名，首次启动把值搬进加密库 | P0 |
| FR-10.3 | 日志脱敏：`Authorization`、`x-api-key`、`api_key` 字段一律掩码；请求/响应正文默认不落盘（可配置开关，默认关） | P0 |
| FR-10.4 | SSRF 防护：源 `base_url` 默认拒绝私网/回环地址（可配置白名单放行），仅允许 http/https | P0 |
| FR-10.5 | 入站限制：请求体大小上限、请求超时、单 key 并发上限、全局并发上限（超出返回 429 + `Retry-After`） | P0 |
| FR-10.6 | 上游限速自守：每源 `rpm_limit` 令牌桶，避免触发上游风控导致封号 | P1 |
| FR-10.7 | 管理面加固：Admin 路由独立鉴权、CSRF 防护（SameSite Cookie + 自定义头校验）、写操作审计 | P1 |
| FR-10.8 | 免责声明：文档明确"免费模型可用性与合规性由使用者自担"，网关不绕过上游 ToS/配额 | P0 |

---

### FR-11 观测性

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-11.1 | 结构化日志（JSON lines，按日轮转）：请求日志、探测日志、任务日志、事件日志 | P0 |
| FR-11.2 | Prometheus 指标 `/metrics`：请求总数/延迟直方图/在途数、按模型与源的成功率、限流次数、回退次数、池规模（按状态）、探测次数与结果分布、上游配额剩余 | P1 |
| FR-11.3 | 请求追踪：接受并生成 `X-Request-Id`，贯穿路由日志与上游请求头 | P0 |
| FR-11.4 | 路由决策明细可查（FR-5.7）：Web 页面可按请求 id 查看候选集与打分 | P1 |
| FR-11.5 | 健康检查：`/healthz`（进程存活）、`/readyz`（池中至少一个 `available` 或明确说明无可用模型） | P0 |

---

### FR-12 配置与持久化

| 编号 | 需求 | 优先级 |
|---|---|---|
| FR-12.1 | 启动配置 `config.json`（或 `.toml`）：监听地址/端口、策略默认值、探测预算、调度表达式、日志级别、安全项 | P0 |
| FR-12.2 | 运行态持久化 `state/`：`sources.json`、`pool.json`、`aliases.json`、`keys.json`、`tasks.json`、`stats.json`、`events.jsonl`、日志目录 | P0 |
| FR-12.3 | 原子写（临时文件 + rename）+ 定期备份轮转（保留最近 7 份） | P0 |
| FR-12.4 | 环境变量覆盖配置（`GW_PORT`、`GW_MASTER_KEY` 等），环境变量优先于文件 | P0 |
| FR-12.5 | schema 版本字段 + 启动时迁移（无版本视为 v1） | P1 |
| FR-12.6 | 配置文件损坏时：拒绝启动并给出明确错误（不静默重置池） | P0 |

---

## 5. 非功能需求（NFR）

| 编号 | 类别 | 要求 |
|---|---|---|
| NFR-1 | 性能 | 非流式请求的网关附加开销 p50 < 15ms；流式请求首字节附加延迟 < 50ms；流式转发**不得全量缓冲**（边收边发）；单进程支持 ≥ 100 并发流式连接 |
| NFR-2 | 可靠性 | 上游异常/超时/非法响应不得导致进程退出；状态文件损坏可回退到最近备份；探测与抓取与请求处理隔离 |
| NFR-3 | 兼容性 | 官方 `openai` 与 `anthropic` Python SDK 的既有用法无需改动即可指向本网关（含 `stream=True`、`tools=[...]`） |
| NFR-4 | 安全 | 见 FR-10；密钥不出明文日志；管理面需鉴权 |
| NFR-5 | 可运维 | 单进程部署（前台运行 + 可选 systemd/Docker）；启动 30s 内可用；提供 `--check-config` 预检 |
| NFR-6 | 可测试 | 单元测试（免费判定、打分、协议映射）+ 集成测试（mock 上游：正常/429/500/超时/慢流）+ 端到端冒烟（真源可选） |
| NFR-7 | 可移植 | Linux x86_64 为主，macOS 尽力支持 |
| NFR-8 | 可维护 | 适配器与策略为可插拔接口；新增一个中转站类型不需要改动路由/协议层 |
| NFR-9 | 法务/合规 | 遵守各上游 ToS；不提供绕过限流的机制（多 key 轮换仅限用户自有账号） |

---

## 6. 数据模型（草案）

### 6.1 `Source`

```json
{
  "id": "openrouter-main",
  "name": "OpenRouter 主账号",
  "type": "openrouter",
  "base_url": "https://openrouter.ai/api",
  "api_key": "openrouter",
  "extra_headers": { "HTTP-Referer": "https://example.com", "X-Title": "llm-api-gateway" },
  "enabled": true,
  "weight": 1.0,
  "timeout_ms": 60000,
  "max_concurrency": 8,
  "rpm_limit": 18,
  "tier": "free",
  "free_rules": null,
  "probe_policy": null,
  "quota": { "checked_at": "2026-09-19T02:00:00Z", "remaining_requests": 37, "limit": 50, "reset_at": "2026-09-20T00:00:00Z" }
}
```

### 6.2 `PoolEntry`

```json
{
  "id": "openrouter-main::deepseek/deepseek-chat-v3:free",
  "source_id": "openrouter-main",
  "model_id": "deepseek/deepseek-chat-v3:free",
  "canonical": "deepseek/deepseek-chat-v3",
  "display_name": "DeepSeek V3 (free)",
  "state": "available",
  "state_reason": "probe_pass x2",
  "is_free": true,
  "free_evidence": "R1:id_endswith_free",
  "context_length": 65536,
  "capabilities": { "tools": true, "json": true, "vision": false, "reasoning": false },
  "created_at": "2026-08-30T12:00:00Z",
  "manual": { "pinned": false, "locked": false, "disabled": false, "weight": 1.0, "note": "" },
  "stats": {
    "window": "24h", "calls": 42, "success": 40, "success_rate": 0.952,
    "latency_p50_ms": 900, "latency_p95_ms": 2400, "ttft_p50_ms": 420,
    "rate_limited": 2, "consecutive_failures": 0,
    "last_success_at": "2026-09-19T01:40:00Z", "last_failure_at": "2026-09-18T22:10:00Z",
    "last_error": null
  },
  "probes": [
    { "ts": "2026-09-19T01:00:00Z", "level": "L2", "latency_ms": 830, "http_status": 200,
      "verdict": "pass", "returned_model": "deepseek/deepseek-chat-v3-0324" }
  ],
  "last_seen_in_catalog": "2026-09-19T00:30:00Z"
}
```

### 6.3 `Alias` / `RouteLog` / `ScheduledTask`

```json
// Alias
{ "name": "auto", "policy": "newest_free_first", "fallback": ["free", "any_available"], "enabled": true }

// RouteLog（一条）
{ "request_id": "req_01H...", "ts": "2026-09-19T02:11:03Z", "protocol": "anthropic",
  "requested_model": "auto", "resolved_alias": "free:newest",
  "candidates": [ { "id": "...::z-ai/glm-4.5:free", "score": 0.91 }, { "id": "...::qwen/qwen3-235b:free", "score": 0.87 } ],
  "attempts": [ { "id": "...::z-ai/glm-4.5:free", "result": "500", "ms": 1200 },
                { "id": "...::qwen/qwen3-235b:free", "result": "ok", "ms": 2100 } ],
  "final": { "id": "...::qwen/qwen3-235b:free", "status": 200, "stream": true } }

// ScheduledTask
{ "name": "discover", "cron": "*/30 * * * *", "timezone": "UTC", "enabled": true,
  "paused": false, "last_run": { "started_at": "...", "ended_at": "...", "ok": true,
  "summary": { "new": 3, "updated": 240, "removed": 1 } }, "next_run": "..." }
```

---

## 7. 接口契约

### 7.1 兼容 API（面向客户端）

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/v1/chat/completions` | OpenAI 兼容（`stream`、`tools`、`response_format`） |
| GET | `/v1/models` | OpenAI 兼容模型列表（`?scope=available\|all\|free`） |
| GET | `/v1/models/{id}` | 单模型信息 |
| POST | `/v1/messages` | Anthropic 兼容（`stream`、`tools`、`system`） |
| POST | `/v1/messages/count_tokens` | Anthropic 精确输入 Token 计数（源需显式声明能力） |
| GET | `/healthz`, `/readyz` | 健康检查 |

**响应头（诊断用，非标准）**：`X-Gateway-Model`、`X-Gateway-Source`、`X-Gateway-Attempts`、`X-Request-Id`

### 7.2 管理 API（面向控制台，均需鉴权）

```
GET    /admin/api/status
GET    /admin/api/sources            POST /admin/api/sources
PATCH  /admin/api/sources/{id}       DELETE /admin/api/sources/{id}
POST   /admin/api/sources/{id}/test
POST   /admin/api/sources/{id}/discover
GET    /admin/api/sources/{id}/quota
POST   /admin/api/sources/{id}/keys          DELETE /admin/api/sources/{id}/keys/{keyId}
GET    /admin/api/models             POST /admin/api/models        # 手动添加
PATCH  /admin/api/models/{id}        DELETE /admin/api/models/{id}
POST   /admin/api/models/{id}/probe
POST   /admin/api/models/probe-all
GET    /admin/api/models/export      POST /admin/api/models/import
GET    /admin/api/aliases            POST /admin/api/aliases       DELETE /admin/api/aliases/{name}
GET    /admin/api/policy             PATCH /admin/api/policy
GET    /admin/api/tasks              POST /admin/api/tasks/{name}/run
POST   /admin/api/tasks/{name}/pause
GET    /admin/api/tasks/{name}/history
GET    /admin/api/events             GET  /admin/api/requests/{requestId}
GET    /admin/api/gateway-keys       POST /admin/api/gateway-keys
POST   /admin/api/login              POST /admin/api/logout
```

### 7.3 配置文件示例（`config.json`）

```json
{
  "schema_version": 1,
  "server": { "bind": "127.0.0.1", "port": 8787, "admin_path": "/admin" },
  "policy": {
    "default_alias": "auto",
    "strategy": "newest_free_first",
    "weights": { "newest": 0.35, "success": 0.25, "latency": 0.2, "context_fit": 0.1, "manual": 0.1 },
    "penalties": { "rate_limit": 0.5, "recent_fail": 0.3 },
    "require_probe_pass": true,
    "max_attempts": 2
  },
  "probe": { "enabled": true, "daily_l2_budget_per_source": 20, "concurrency": 3, "timeout_ms": 15000 },
  "schedule": {
    "discover": "*/30 * * * *",
    "probe_new": "*/10 * * * *",
    "probe_recheck": "0 */6 * * *",
    "quota_reset": "5 0 * * *",
    "pool_gc": "30 0 * * *",
    "source_health": "*/15 * * * *"
  },
  "security": {
    "master_key_env": "GW_MASTER_KEY",
    "allow_private_sources": false,
    "log_payloads": false,
    "max_body_bytes": 4194304
  }
}
```

---

## 8. 技术选型与关键技术决策

> D1 已于 2026-09-20 定案（见 §8.1/§8.2），M0 spike 四项门槛全部通过，证据见 `docs/tech-spike.md`。

### 8.1 D1 定案：语言与运行时

**结论：Go 1.27（单进程、单二进制、零第三方依赖）。**

**为什么是 Go**：本项目的需求剖面是纯 IO 编排——HTTP 服务端+客户端、TLS、SSE 流式反代、定时任务、JSON、静态页面托管。Go 的 stdlib 把这些全部覆盖（`net/http`、`crypto/tls`、`http.Flusher`、`encoding/json`、`go:embed`），静态链接产出单二进制（NFR-5），并发模型天然适配流式转发（NFR-1），且零第三方依赖（D10）。

**语言对比（对照本项目需求剖面）**：

| 维度 | **Go**（选定） | Python/FastAPI | Rust/axum | TS/Node |
|---|---|---|---|---|
| HTTP 服务端 + 客户端 | ✅ stdlib | ✅ 框架+httpx | ✅ 框架+reqwest | ✅ 框架 |
| SSE 流式反代 | ✅ `http.Flusher` + 自写拷贝循环 | ⚠️ 需注意逐块 flush | ✅ | ✅ |
| 定时任务 | ✅ goroutine + ticker | ✅ APScheduler | ✅ tokio | ✅ |
| JSON / 哈希 / AES-GCM | ✅ stdlib | ✅ | ✅ | ✅ |
| 静态资源内嵌托管 | ✅ `embed` | ✅ | ✅ | ✅ |
| 单二进制部署（NFR-5） | ✅ ~15MB | ❌ 需解释器/venv | ✅ | ⚠️ 需打包 |
| 100+ 并发流（NFR-1） | ✅ 天然 | ✅ IO 密集够用 | ✅ | ✅ |
| 开发速度（协议翻译是大头） | 中 | 快 | 慢 | 中 |
| 第三方依赖需求 | **0** | 多 | 多 | 多 |

**M0 门槛结果**（2026-09-20，Ubuntu 22.04 / x86_64 / Go 1.27.1）：

| 门槛 | 结果 |
|---|---|
| G1 工具链：build/vet/test 全绿 | ✅ 6 包测试全过，`go vet` 无输出 |
| G2 真实上游：HTTPS + JSON + 免费判定 | ✅ 447 模型 / 25 免费（R1=22、R2=3），并支持读取上游配额（不耗推理额度） |
| G3 服务端 + SSE 流式透传不缓冲 | ✅ mock 400ms/块 → 观测间隔 403/399/403ms；另有确定性 gated 测试 |
| G4 后台周期任务不阻塞请求路径 | ✅ 5s 间隔任务按期执行；`Start()` <100ms 返回；任务不自我并发 |

**被否决的方案**：二开 new-api / LiteLLM（AGPL 或许可受限，且**均未做「免费模型自动发现 + 最新优先」**这一核心差异化）。

### 8.2 其它决策

| 编号 | 决策 | 结论 | 理由 |
|---|---|---|---|
| D2 | 协议翻译策略 | **原生直通优先，翻译兜底** | OpenRouter 同时提供 OpenAI 与 Anthropic 两种协议入口，直通可零损耗 |
| D3 | 免费判定实现 | **规则引擎（R1–R7）**，不用 LLM 推测 | 可解释、可测试、可配置；OpenRouter 上实测命中 R1/R2，R4 默认关闭。R6 用于目录无价格的源（ModelScope：35 条目录 → 33 条 chat → 全部 R6），R7 用于剔除混入的非 chat 条目 |
| D8 | 虚拟模型如何暴露给客户端 | **`/v1/models` 与路由共用同一份词表（`router.DefaultPolicyName` + `config.Policies`，经 `Router.Policies()` 读出），策略名置顶、`created=0`、`owned_by=gateway`、带 description** | Agent 客户端（Cline/各类 SDK）只能从 `/v1/models` 里选模型，网关接受却不列出的名字等于不存在。两份词表会漂移，而漂移的症状是"客户端坏了"——两处必须同源。`created=0` 表示"非目录条目、无发布日期"，不伪造时间戳把策略排到所有真实模型之上；不受 scope 过滤是因为 scope 描述的是池，而策略名是网关的属性。`auto` 即使没出现在 `policies[]` 里也必须被列出并可用（省略 `model` 会落到它） |
| D7 | 多源目录形状差异 | **按源类型选可插拔 `catalog.Provider`**（`catalog.KindForType`），能力按需实现 | 抓取路径仍然是单一入口（`discoverSource`），新源接入只加适配器与配置，不动探测与路由；L1 端点统计与配额自检是可选能力，缺失时自动降级（不把 404 记成探测失败）。见 `docs/SOURCES.md` |
| D4 | 存储 | **JSON 文件 + JSONL 日志**（原子写 + 备份轮转），SQLite 延后 | 单进程规模够用，免 CGO/依赖 |
| D5 | "最新优先"落点 | 作为**默认策略**而非唯一规则；新模型必须通过探测才可路由 | 避免最新但不可用的模型拖垮服务质量 |
| D6 | Web 前端 | **无构建静态页面（原生 JS）+ `embed` 内嵌** | 不引入 Node 工具链，单二进制自带控制台 |
| D7 | 后台任务实现 | **goroutine + ticker**，任务与请求路径解耦、同类任务互斥 | M0 已验证（G4） |
| D8 | 出站 HTTP 客户端 | 自建 `http.Client`：**不设整体 Timeout**，只设连接/TLS/响应头等分阶段上界 | 整体超时会截断 SSE 流（NFR-1） |
| D9 | 重试边界 | **仅首字节写入前可重试**；已开始输出后只记录并终止 | 流式响应无法回滚（FR-5.6） |
| D10 | 依赖策略 | 优先 stdlib；引入第三方需有明确不可替代理由 | 供应链与长期可维护性 |
| D21 | Responses API 的实现方式 | **只做出站翻译（Responses → Chat Completions），不做上游原生直通**；不支持的能力一律显式 `400`，不静默忽略 | 上游没有可用的原生 Responses：OpenRouter 的实现是**无状态**的，显式 `store:true` 与非空 `previous_response_id` 直接 400，且它的流式事件名（`response.content_part.delta`、`response.done`）与 OpenAI 标准不一致，官方 SDK 按标准事件解析会失败。直通要新增 `responses` 协议声明、配置校验与控制台下拉，还要为每个模型判断"是否真的支持"，收益远小于成本。翻译路径复用现成的抓取→探测→路由→计费→故障转移，源侧零改动。代价：翻译路径无法像 chat 直通那样原样转发未知字段，因此这类字段改为"接受但丢弃并记日志"，并在 FR-6.11 里逐项写明 |
| D22 | `/v1/models` 是否列出真实模型 | **只列路由策略名，不列真实模型**；`?scope=` 接受但忽略；原始池走管理面 `GET /admin/api/models` 与 `gateway pool` CLI | 列出真实模型等于把"点名某个上游模型"的能力交给客户端，绕过了网关存在的理由——默认路由到最新可用免费模型。策略名已经覆盖了"我要什么能力"的表达（`auto`、`vision`、自定义策略），而具体模型是网关的运行时决定。隐藏不等于禁止：请求里直接写真实模型名仍然可路由（便于排障），只是不再被"推荐"。代价：客户端无法从列表里发现某个具体模型是否存在，排障要看管理面；这是有意的取舍 |
| D23 | 上游密钥的存放方式 | **加密存放在 `<state_dir>/secrets.json`，密钥文件 `secrets.key` 与之分离（均 0600）**；`config.json` 只写密钥**名字**（`sources[].api_key`，一个源一把，D24）；页面只显示掩码；不再从环境变量读取 | 环境变量由启动者掌握：改一个 key 要改 `/etc/.../env` 并重启，CLI 完全无法读写，运维必须知道部署的密钥布局。放进状态目录后，控制台、CLI、服务看到的是同一份数据。加密而不是明文：状态目录会被打包、备份、scp 出去排障，明文 JSON 会让"我复制一份状态看看"变成"我泄露了所有上游密钥"；密钥文件单独存放，复制走的状态目录没有它就解不开。这不是口令派生方案——没有口令可丢，它防的是误拷贝，不是 root 入侵（root 两个文件都能读，权限也拦不住）。旧的 `api_key_env` 写法仍然能加载：变量名会被当作密钥名，首次启动时把值搬进加密库 |
| D24 | 一个抓取源对应几把 api_key | **一把**；`sources[].api_key` 是单值，新增源时 `id` **必填**并同时指定密钥 | 多账号绕配额是另一个功能，原来的"名字列表"让控制台要求运维给每个名字起一个他并不需要的名字。单值让配置、控制台、CLI 三处的形状一致：一个源、一个 id、一个密钥。代价：同一站点要用多账号只能建成多个源（各自有独立 id 与池条目），这本来也是更清晰的模型 |

---

## 9. 里程碑与迭代计划

| 里程碑 | 内容 | 产出/验收 |
|---|---|---|
| **M0 技术验证** ✅ 2026-09-20 | 语言定案 + 四项门槛验证 | ✅ 完成：Go 1.27.1；真实目录 447 模型/25 免费；SSE 真流式（403/399/403ms）；周期任务按期执行。见 `docs/tech-spike.md` |
| **M1 抓取 + 探测 + 池** ✅ 2026-09-20 | FR-1、FR-2、FR-3、FR-4 + 池持久化 + CLI `discover` / `probe` / `pool` / `check-key` / `init` | ✅ 完成：多源配置、免费判定 R1–R5、L0/L1/L2 探测与每日预算守卫、状态机（含 FR-5.9 网络错误不惩罚）、多 key 轮换与源级限速、原子写 + 备份的池持久化。证据与偏差见 `docs/tech-spike.md` §6，演示见 `scripts/demo.sh` |
| **M2 OpenAI 兼容 + 路由** ✅ 2026-09-20 | FR-5（含打分与熔断）、FR-6.1/6.3/6.4/6.5/6.6/6.8/6.9、FR-4.2、FR-11.3 | ✅ 完成：能力门控（tools/vision/json/上下文）、加权打分（权重可配）、模型级+源级熔断、请求统计回写（含 p50/p95/TTFT）、官方 `openai` SDK 四项冒烟全过。证据见 `docs/tech-spike.md` §7 |
| **M3 流式 + Anthropic 兼容** ✅ 2026-09-21 | FR-6.2/6.3/6.5/6.6/6.7/6.8（Anthropic 入口、字段与 SSE 双向映射、错误信封）、FR-6.4（协议直通优先） | ✅ 完成：`POST /v1/messages` 与 OpenAI 入口并存；协议直通优先，必要时双向翻译（含工具调用与 SSE 事件）；官方 `anthropic` SDK 四项冒烟通过；演示脚本同时展示两条路径。证据见 `docs/tech-spike.md` §8 |
| **M4 调度 + 管理 API + Web** ✅ 核心交付 | FR-7、FR-8、FR-9、FR-10、FR-11、内部管理面与控制台、网关自身鉴权、指标与路由追溯、SDK 冒烟（Anthropic 原生直通） | ✅ 完成核心：多源配置持久化、探测预算与逆退、状态机、熔断、请求统计回写、协议直通、管理面基础、控制台登录与静态资产、官方 Anthropic SDK 测试通过。未做完的部分：完整 CSS 细节、所有表格的筛选/分页、完整监控图表面板、任务运行历史完整呈现。
| 证据参考 | `docs/tech-spike.md` §8（协议直通与映射证据）、`scripts/demo.sh`（第 13/14 步）、`scripts/sdk-smoke-anthropic.py`（Anthropic SDK 冒烟 4/4 PASS）、`internal/auth/keys_test.go`（鉴权 7 用例）、`internal/router/router_test.go`（打分与熔断 12 用例）、`internal/admin/admin_test.go`（管理面基础 3 用例） |
| **M5 观测 + 打包 + 验收** ✅ 2026-09-22 | FR-11、FR-12、NFR 达标验证、Docker/systemd、配置预检、验收自动化 | ✅ 完成：容器镜像（37.3MB，非 root + 健康检查 + 卷持久化）、compose 编排、systemd 单元与安装脚本、`gateway check-config` 预检、`cmd/loadgen` 压测（非流式附加开销 p50 **+0.5ms**、流式 TTFT 附加 **+0.4ms**、100 并发流 4316 req/s 零错误）、AT-1~AT-14 **14/14 通过**。详见 `docs/M5.md` |

---

## 10. 风险与缓解

| 编号 | 风险 | 影响 | 缓解 |
|---|---|---|---|
| R1 | 上游目录/接口契约变更（字段改名、免费判定失效、Anthropic 端点调整） | 中 | 免费判定规则可配置（R1–R5）；`raw_metadata` 留档；契约回归测试；发现异常时告警而非静默判为不免费 |
| R2 | 免费档配额极小（OpenRouter 免费档 50 请求/日，账号级共享） | 高 | FR-3.2 探测预算（L1 优先、L2 限量）+ 被动学习模式 + 可配多个 key/源 |
| R3 | 免费模型质量/稳定性差，导致用户体验波动 | 中 | 新模型准入门槛、成功率与延迟参与打分、熔断与故障转移、`/v1/models` 只暴露 `available`；**FR-4.8 具名即钉住后风险从"静默劣化"变为"显式失败"**——点名一个 `degraded`/已隔离模型的客户端会开始收到 4xx/503 而非悄悄换模型。这是内测期有意接受的取舍（实测 7 天内 22 个请求有 10 个正在吃静默替换，其中 8 个是 `DeepSeek-V4.1-Flash` 被换成不支持工具调用的模型）。缓解手段是让错误可诊断：分档状态码 + 每源 `state`/`reason` + `retry_after_seconds`，运维据此把模型重新置为 `available` 即可恢复，而不是猜 |
| R4 | 上游风控/封号（高频探测或抓取） | 中 | 每源 `rpm_limit` 令牌桶、并发上限、退避与抖动、默认保守预算 |
| R5 | 协议翻译不完整（工具调用、thinking 块、多模态块） | 中 | 直通优先；显式不支持清单；未知字段记录并提示；SDK 回归用例 |
| R6 | "最新优先"选到刚上线但极不稳定的模型 | 中 | FR-5.1⑤ 准入门槛 + 抖动 + 快速熔断 |
| R7 | **本机网络偶发故障（M0 实测：真实请求首次尝试因 `lookup openrouter.ai: i/o timeout` 失败；目录抓取 447 条目耗时 11–15s）** | 中 | FR-5.9（网络错误不惩罚模型）+ 请求内重试；DNS 缓存/重试与更长 dial 超时；目录结果落盘缓存；启动不强制拉取全量目录 |
| R8 | 状态文件写入竞争/损坏 | 低 | 原子写 + 备份轮转 + 启动校验 |
| R9 | 单点故障、无高可用 | 低（本期非目标） | 文档明确；后续可选多实例 + 共享状态 |

---

## 11. 验收标准（端到端）

| 编号 | 场景 | 期望结果 |
|---|---|---|
| AT-1 | 新增 OpenRouter 源并填入 key → 测试 | 返回 key 有效、剩余配额；不入库明文 key |
| AT-2 | 触发抓取 | 候选模型入库，含 `free_evidence`；日志记录新增/更新/移除计数 |
| AT-3 | 触发探测 | 只探测预算内数量；通过者 `available`；429 者 `degraded` 且有冷却；401 者源级告警 |
| AT-4 | `openai` SDK 非流式调用 `model="auto"` | 200 + 正常内容；响应头显示实际模型与尝试次数 |
| AT-5 | `openai` SDK 流式调用 | 逐块到达（非一次性缓冲）；首块延迟符合 NFR-1 |
| AT-6 | `anthropic` SDK 流式调用（含工具调用） | 事件序列符合 Anthropic 规范；工具参数分片正确拼接 |
| AT-7 | 强制**得分最高**的上游返回 429，再触发 `model="auto"` 请求 | 自动切换到另一模型并成功（`attempts>=2`）；被限流模型进入冷却。<br>⚠️ 该用例**必须先于其他 `auto` 请求执行**：第一次 429 会把该模型降级并扣分，此后 `auto` 不再选它，回退就观察不到了（`scripts/acceptance.sh` 里 AT-7 已前移至 AT-4 之前并注明原因） |
| AT-8 | 全部模型不可用 | 返回结构化错误（OpenAI/Anthropic 各自格式），进程不崩 |
| AT-9 | 定时任务到点自动执行 | 任务历史可见；重启后调度恢复（FR-7.6） |
| AT-10 | 浏览器完成 FR-9 全流程 | 无需 CLI 即可完成源/密钥/模型配置与探测 |
| AT-11 | 探测预算耗尽后继续请求真实流量 | 不因探测而 429；状态通过被动学习更新 |
| AT-12 | 崩溃后重启 | 池、别名、任务状态从最近快照恢复 |
| AT-13 | 密钥明文检查 | 全部日志与 API 响应中无明文 api_key |
| AT-14 | `/metrics` 与 `/healthz` | 指标齐全、健康状态正确反映池状态 |
| AT-15 | 请求一个池中存在的具名模型 | 200，且 `X-Gateway-Model` **等于请求的名字**（不再是"某个模型"） |
| AT-16 | 请求一个池中不存在的名字 | `404 unknown_model`，`param` 回显该名字；**不再是 200 + 别的模型** |
| AT-17 | 请求 `free` / `free:newest` | `503 model_name_removed` 且 `replacement="auto"` |
| AT-18 | 请求一个存在但不支持本次所需能力的模型 | `400 model_lacks_capability`，`missing` 列出缺项；去掉该能力要求后同一模型正常 200 |
| AT-19 | `POST /v1/responses`：非流式、流式、函数调用、不支持能力 | 非流式返回完整 `response` 对象与 `usage`；流式事件顺序为 `created`→…→`completed` 且 `sequence_number` 递增；工具调用产生 `function_call` 输出项；`previous_response_id` 等返回 `400 unsupported_previous_response_id` |

---

## 12. 开放问题（待确认）

| 编号 | 问题 | 影响 |
|---|---|---|
| Q1 | 是否允许"免费优先、付费兜底"？（若允许，需要用户自备付费 key 与预算上限） | 影响路由策略与池分类 |
| Q2 | 是否需要 embeddings / 图像 / 语音端点？ | 影响协议层范围 |
| Q3 | 是否需要多用户（各自独立的网关 key 与配额）？ | 影响鉴权与限额设计（FR-10） |
| Q4 | ~~部署形态：本地单机 / Docker / systemd？~~ | ✅ **已解决**：三种都提供 —— 前台 `make serve`、`Dockerfile`+`docker-compose.yml`、`deploy/llm-api-gateway.service`+`deploy/install.sh`（systemd 支持开机自启） |
| Q5 | 主要客户端清单（Claude Code / Cline / Continue / 自研）？用于确定兼容优先级 | 影响 FR-6 的实现顺序与字段覆盖 |
| Q6 | 是否接受"网关自身不存储对话内容"？ | 影响调试能力（排障时无法回看请求体） |
| Q7 | 探测预算默认值是否按"50 请求/日"账号设定（即 L2 每日 ≤10）？ | 影响 FR-3.2 默认参数 |

---

## 13. 参考资料

- OpenRouter Models API（目录、`pricing`、免费变体）：<https://openrouter.ai/docs/guides/overview/models>
- OpenRouter 模型变体与 `:free` 语义：<https://openrouter.ai/docs/guides/routing/model-variants/overview>
- OpenRouter Anthropic 兼容端点 `/api/v1/messages`：<https://openrouter.ai/docs/api/api-reference/anthropic-messages/create-messages>
- OpenRouter 速率与额度限制（免费档 20/分、50/日；充值 >$10 后 1000/日；`429`/`402` 处理）：<https://openrouter.ai/docs/api_reference/limits>
- Anthropic Messages API 与流式事件：<https://platform.claude.com/docs/en/build-with-claude/streaming>
- OpenAI Chat Completions 与 SSE 流式：<https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create/>
- Go 1.27 版本下载（官方 tarball）：<https://go.dev/dl/>
- Go `net/http` 与 `httputil.ReverseProxy`（流式反代参考）：<https://pkg.go.dev/net/http/httputil>
- new-api（Go 网关，架构参考）：<https://github.com/Calcium-Ion/new-api>
- GoModel（Go 网关，MIT，架构参考）：<https://github.com/ENTERPILOT/GoModel>