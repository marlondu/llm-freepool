# M0 技术验证报告（tech spike）

| 项 | 值 |
|---|---|
| 日期 | 2026-09-20 |
| 语言/工具链 | Go 1.27.1 linux/amd64（官方 tarball） |
| 结论 | ✅ **四项门槛全部通过**，选定方案 A（Go 单进程单二进制），需求文档 §8 已按此改写 |
| 关联文档 | `docs/requirements.md`（需求）、`scripts/m0-demo.sh`（可复现实验） |

---

## 1. 门槛与结果

| # | 门槛 | 结果 | 证据 |
|---|---|---|---|
| G1 | 工具链可用：编译 / 静态检查 / 测试全绿 | ✅ | `go build ./...`、`go vet ./...`（无输出）、`go test ./...` 6 包全过；`gofmt -l` 无待格式化文件 |
| G2 | 出站 HTTPS + JSON + 免费判定（真实上游） | ✅ | 真实拉取 OpenRouter 目录：**447 个模型，25 个免费**，R1=22 / R2=3，耗时约 11–15s |
| G3 | HTTP 服务端 + SSE 流式透传（不缓冲） | ✅ | mock 上游 400ms/块 → 客户端观测间隔 **403 / 399 / 403 ms**；另有确定性 gated 测试（不放行第二块，若缓冲则首块永不出现） |
| G4 | 后台周期任务不阻塞请求路径 | ✅ | `-refresh 5s` 运行 13s：发现任务在启动 + 5s + 10s 各执行一次；`Start()` 立即返回（测试断言 <100ms）；任务不自我并发 |

复现命令：

```bash
# G1
go vet ./... && go test ./...

# G2（真实网络，不消耗推理配额：/models 是公开端点）
go run ./cmd/freepool -discover -top 10

# G2b（读取上游配额，同样不消耗推理配额）
go run ./cmd/freepool -check-key

# G3 + G4（本地 mock，零上游消耗）
./scripts/m0-demo.sh
```

---

## 2. 已落地的实现（垂直切片）

```
cmd/freepool/          服务进程：目录发现、池、路由、OpenAI 兼容入口、周期任务
cmd/mockupstream/     OpenAI 兼容 mock 中转站（流式/非流式/可注入 429）
internal/catalog/     目录抓取（FR-2.1）、免费判定规则 R1–R5（FR-2.2）、配额查询（FR-1.4）
internal/pool/        池条目、状态机常量、newest-free-first 候选排序与过滤（FR-4、FR-5.1）
internal/gateway/     OpenAI 入口、模型改写、流式透传、首字节前重试、状态回写（FR-5.3/5.6、FR-6.1）
internal/sched/       周期任务、互斥、手动触发、运行历史（FR-7.3/7.4/7.7）
internal/sse/         SSE 编解码（为 M3 的 Anthropic 翻译预留）
```

测试覆盖（`go test ./...`）：免费判定 12 个用例、池排序/过滤/状态保持、流式增量、429 故障转移、空池错误、`/v1/models` 只暴露可路由模型、调度器周期/互斥/手动触发。

---

## 3. 真实上游验证记录

```
$ go run ./cmd/freepool -discover -top 5
catalog   : https://openrouter.ai/api/v1
fetched   : 447 models in 10.951s
free      : 25 models
  rule R1:id_endswith_free      22
  rule R2:zero_pricing          3
newest 5 free models:
  inclusionai/ling-3.0-flash-vl:free    ctx=262144  created=2026-09-10  tools=true  evidence=R1
  nex-agi/nex-n2.5-mini:free            ctx=262144  created=2026-09-08  tools=true  evidence=R1
  nex-agi/nex-n2.5-pro:free             ctx=262144  created=2026-09-08  tools=true  evidence=R1
  inclusionai/ling-3.0-flash-sante:free ctx=262144  created=2026-09-04  tools=true  evidence=R1
  inclusionai/ling-3.0-flash-fin:free   ctx=262144  created=2026-08-27  tools=true  evidence=R1

$ go run ./cmd/freepool -check-key
label        : sk-or-v1-32d...a4d
free tier    : false
limit remain : 0.9750
```

真实流式请求（`model=auto`，`max_tokens=24`，共消耗 **1 次**免费请求额度）：

```
HTTP/1.1 200 OK
Content-Type: text/event-stream
X-Gateway-Model: nex-agi/nex-n2.5-mini:free
X-Gateway-Attempts: 2
```

```
08:23:50.917  data: {"id":"gen-...","object":"chat.completion.chunk","model":"nex-agi/nex-n2.5-...
08:23:50.938  data: {...}
08:23:50.951  data: [DONE]
```

第一次尝试的失败原因（网关侧日志）：

```
level=WARN msg="upstream dial failed" model=inclusionai/ling-3.0-flash-vl:free attempt=1
  err="upstream request: Post https://openrouter.ai/api/v1/chat/completions: dial tcp: lookup openrouter.ai: i/o timeout"
level=INFO msg="request served" model=nex-agi/nex-n2.5-mini:free attempt=2 bytes=1687
```

本地 mock 端到端（`./scripts/m0-demo.sh` 摘要）：

```
discovery complete  free_models=2 inserted=2 pool_size=2 available=2     # 付费模型被正确过滤
/v1/models -> [mock/alpha:free, mock/beta:free]                          # newest first
streaming:  29.412 → 29.815 → 30.214 → 30.617   (间隔 403/399/403 ms)    # 真流式
failover:   request mock/alpha:free → 429 → served by mock/beta:free
            X-Gateway-Attempts: 2
/readyz -> {available: 1, degraded: 1}                                   # 状态机回写
```

---

## 4. 关键发现（影响 M1 设计）

| # | 发现 | 影响 / 行动 |
|---|---|---|
| F1 | **本机 DNS 解析偶发超时**，真实请求首次尝试因此失败（`lookup openrouter.ai: i/o timeout`）；目录抓取也偏慢（447 条目 11–15s） | ① 网关需区分"网关侧网络故障"与"上游拒绝"——**不能因为自己的网络抖动把模型降级**（新增 FR-5.9）② 加 DNS 缓存/重试与更长 dial 超时 ③ 目录抓取结果要落盘缓存，避免每次启动/重启都打上游 |
| F2 | 免费模型占比很低：**25 / 447 ≈ 5.6%**，其中 22 个靠 R1（`:free` 后缀）、3 个靠 R2（价格全零） | R1 是主判据，R2 是必要补充；R4（名字含 free）保持关闭，避免误纳付费模型 |
| F3 | OpenRouter 非免费档（`is_free_tier=false`），免费模型仍有账号级每日上限 | FR-3.2 探测配额预算是**必需**的，不是优化项；L1（端点统计查询）应优先于 L2（真实对话探测） |
| F4 | `newest_free_first` 生效（确实选了最新的可用免费模型），但 newest 模型首次失败源于**网络**而非模型 | 需按错误类型分级惩罚：网络错误不计入模型连续失败计数（配合 F1） |
| F5 | 池目前仅在内存，重启即丢失；发现任务每次都会重新 upsert 全量目录 | M1 必须先补持久化（原子写 + 备份），再补探测；否则重启后 `available` 状态会丢 |
| F6 | 免费模型的上下文/能力差异大（`ctx` 从 65k 到 1M，部分无 tools） | 路由的能力过滤（`NeedTools`/`MinContext`）在 M1 就要接上请求参数，不能只看"最新" |

---

## 5. M0 未做的事（有意为之，留给 M1/M2）

- **无探测（FR-3）**：发现后的模型直接标记为 `available`（`-state=available` 的 M0 捷径）。**这是当前唯一偏离 FR-5.1⑤ 的地方**；M1 实现 L0/L1/L2 探测后，默认回到 `candidate` 并只在探测通过后进入路由。
- **无持久化（FR-12）**：见 F5。
- **无 Anthropic 入口（FR-6.2/6.7）**：`internal/sse` 已为其预留。
- **无管理 API 与 Web 控制台（FR-8/FR-9）**。
- **无鉴权（FR-10）**：网关当前不校验客户端 key。
- **仅两路重试**：熔断器、限流令牌桶、源级多 key 轮换未实现。

---

## 6. M1 完成情况（2026-09-20）

第 4 节列的 F1~F6 已逐项落实，M1 里程碑（FR-1~FR-4 + CLI）完成：

| M1 项 | 结果 | 证据 |
|---|---|---|
| 池持久化（F5） | ✅ `internal/store`：原子写（temp+fsync+rename）、时间戳备份轮转（默认 7 份）、损坏时回退到最近可用备份并告警；状态文件权限 0600；仅在池版本变化时落盘 | `internal/store/store_test.go`（含“marshal 失败不得截断旧文件”“损坏主文件回退备份”）；演示第 5/10 步展示重启后池与状态保留 |
| 探测状态机（FR-3） | ✅ L0/L1/L2 分级 + `pool.ApplyProbe` 统一迁移；`available` 默认 6h 复检；429 → degraded + 冷却；401/403 → 隔离 + 源级停止；退避 5m/15m/1h/6h/24h；隔离恢复需连续 2 次成功 | `internal/pool/health_test.go`（11 个用例）、`internal/probe/probe_test.go`（14 个用例） |
| 探测配额预算（FR-3.2） | ✅ 每源每日 L2 上限（默认 10，可配）；优先级排序（未验证 → 失败到期 → 例行复检）；L1 端点统计零配额通过；预算耗尽报告 `skipped_budget`；预算随 UTC 日重置 | 演示第 3 步：`probed 2 of 3 ... budget-skipped 1`；`TestBudgetStopsQuotaSpending`、`TestL1PassSpendsNoQuota` |
| 按错误类型区分惩罚（F1/F4 → FR-5.9） | ✅ 传输层失败（DNS/连接/TLS）归类为 `network_error`：只安排重试、不计入连续失败、不改状态；网关请求路径同样处理 | `TestNetworkErrorDoesNotPenalize`、`TestNetworkErrorFromProberDoesNotDegrade` |
| 源级多 key 与 `rpm_limit`（FR-1.3/1.6） | ✅ 429/402/401/403 逐 key 冷却并轮换；单 key 冷却时**回退使用**而非本地报错（避免把上游限流变成网关 502）；token bucket 限速（突发上限 5，按 rpm 补充） | `internal/upstream/upstream_test.go`（7 个用例） |
| 多源与源码配置（FR-1.2、FR-12.1 子集） | ✅ `config.json`：多源、每源密钥环境变量、请求头、开关、速率上限、免费规则覆盖；未知字段与非法值拒绝启动；`GW_BIND/GW_PORT/GW_STATE_DIR` 覆盖 | `internal/config/config_test.go`（12 个用例） |
| CLI（M1 验收项） | ✅ `discover` / `probe` / `pool` / `check-key` / `init`，均支持 `-json` | `./scripts/demo.sh` 全流程 |
| `go test -race` 纳入验证（原第 5 项） | ✅ 全部包通过 | 见提交时的验证记录 |

**有意推迟的项**：

- **网关自身鉴权（FR-10）推迟到 M4**（里程碑表将 FR-10 列在 M4）。M1 已完成相关的密钥卫生：不转发客户端凭证、密钥不入配置文件/日志、状态文件 0600。
- **Anthropic `/v1/messages`（FR-6.2/6.7）在 M3**；`internal/sse` 已就位。
- **路由打分权重（FR-5.1 的 w_/p_ 系数）在 M2**；M1 的路由是“最新可用优先”的确定性排序。
- **`internal/sse` 与 CLI 层尚无单测**：前者随 M3 翻译器一起补，后者目前靠演示脚本覆盖。

**M1 中相对 FR-3.1 的一处有意偏差**：允许 L1（端点统计）作为可用性门槛（`probe.trust_l1`，默认开）。
理由是它零配额，能把每日 50 次额度全部留给真实流量；扫 `trust_l1: false` 则严格回到
“必须真实调用通过”。该选择已写入 README 的配置说明。

## 7. M2 完成情况（2026-09-20）

M2 里程碑（OpenAI 入口补完 + 路由打分 + 熔断 + 统计回写）完成：

| M2 项 | 结果 | 证据 |
|---|---|---|
| 请求能力门控（FR-5.2 / FR-6.1） | ✅ 解析 `tools`/`tool_choice`/`response_format` 与消息内容，得出"需工具 / 需视觉 / 需 JSON / 需上下文"；不满足的模型**直接被过滤**（不再只是打分排序） | `TestRequestCapabilitiesFilterCandidates`；演示第 8 步：普通请求选最新模型，带 tools 的请求自动跳过它 |
| 路由打分（FR-5.1 完整式） | ✅ `internal/router`：`score = w_new·新近度 + w_success·成功率 + w_latency·延迟 + w_ctx·上下文余量 + w_manual·人工权重 − p_ratelimit·限流率 − p_recentfail·近期失败`；权重/惩罚全部可在 `config.json` 调整，固定场景（pinned）优先，显式指定的模型提到最前 | `internal/router` 12 个用例：新近度默认胜出、改权重后成功率/人工权重可翻盘、限流惩罚可翻盘、上下文余量项有效、未验证模型默认排除 |
| 请求统计回写（FR-4.2） | ✅ 每次真实请求记录 calls/success/failures/rate_limited/client_errors、延迟与 TTFT 环形样本（保留 32 个，可算真实 p50/p95，非估算）；窗口 24h 滚动 | `TestSuccessRecordsLatencyAndTTFT`、`TestStatsCountOutcomes`；`freepool pool` 新增 CALLS/OK%/p50 列 |
| 熔断（FR-5.4） | ✅ 模型级：最小样本数 + 错误率阈值开启，冷却指数退避（2m→15m 封顶），半开探测窗口限制只放行一批；成功即恢复；4xx（请求自身问题）**不计入**熔断。源级：由各条目标本聚合的错误率避开整源，且不会把可用源全部避开 | `internal/pool/stats_test.go` 8 个用例（含半开窗口、退避增长、客户端错误不计）、`TestClientErrorsDoNotCountAgainstTheModel`、`TestUnhealthySourceIsAvoided` |
| 官方 SDK 冒烟（AT-4/AT-5） | ✅ `make sdk-smoke`：用官方 `openai` Python SDK 跑非流式、流式、`/v1/models`、工具调用四项，并验证路由头（`X-Gateway-Model`/`Attempts`/`Request-Id`）可达 SDK 用户 | `scripts/sdk-smoke.py`，四项全部 PASS |
| 未知字段处理（FR-6.9） | ✅ 保留白名单之外的字段继续透传，但记入 debug 日志，避免"静默行为差异" | `unknownRequestFields` + 请求路径日志 |

**修掉的一个真实缺陷（并发与预算）**：探测预算原先在 worker goroutine 内消耗，`concurrency > 1` 时"谁花掉当日最后一个名额"由 goroutine 调度决定而不是队列优先级 —— 实测出现过最旧的模型抢在次新模型之前被探测。现改为在派发循环中按队列顺序**预留**名额，若 L1 已给出结论则**退还**，兼顾确定性与不浪费配额。回归测试 `TestBudgetFollowsQueueOrderNotScheduling`（4 条目/预算 3/并发 2 × 10 轮）经验证在旧实现下会失败（第 4 轮即复现），修复后连续 5 轮 `-race` 通过。

**M2 与需求的对应关系**：FR-5.1 的公式已全部落地，其中 `w_ctx` 语义定为**上下文余量**（余量越大得分越高，避免把小请求送给刚刚够用的窗口）；`policy.require_probe_pass=false` 时才允许未验证模型参与路由（默认不允许）。

## 8. M3 完成情况（2026-09-21）

M3 里程碑（Anthropic 兼容 + 协议直通）完成：

| M3 项 | 结果 | 证据 |
|---|---|---|
| Anthropic 入口（FR-6.2/6.3） | ✅ `POST /v1/messages`，与 OpenAI 入口并存，共用同一套池与打分路由；接受 `x-api-key` 与 `anthropic-version`（缺省 2023-06-01）并透传；`max_tokens` 缺失按 Anthropic 语义返回 400 | `internal/anthropic`（11 个用例）、`TestMessagesTranslatedFromOpenAISource`、`TestMessagesValidationUsesAnthropicEnvelope` |
| 协议直通优先（FR-6.4） | ✅ `sources[].protocols` 声明源支持的协议；同协议则只改模型名直接转发（未知字段与 `ping` 事件原样保留），否则双向翻译。OpenRouter 类型默认 `["openai","anthropic"]` | 演示第 13/14 步：同一份 Anthropic 请求，翻译路径上游命中 `/chat/completions`，直通路径命中 `/messages` 且 mock 的 `ping` 事件被原样转发 |
| 字段映射（FR-6.5/6.6） | ✅ `system`↔system 消息、`tool_result` 拆分、`tool_use`↔`tool_calls`、`max_tokens`、`stop`、`tool_choice`（`any`↔`required`）、图像 base64↔data URL；无对应字段（`top_k`、`thinking`）丢弃并记日志 | `internal/translate` 12 个用例，含“工具结果必须紧跟 assistant 的 tool_calls”与非法 JSON 参数包装 |
| SSE 双向映射（FR-6.7） | ✅ OpenAI 松散 delta ↔ Anthropic `message_start`/`content_block_*`/`message_delta`/`message_stop`；工具参数分片 ↔ `input_json_delta`；流结束必然闭合块并发 `message_stop`（即使上游没有 `[DONE]`） | `internal/translate` 流式用例 8 个 + `internal/sse` 用例 8 个（多行 data、CRLF、1MB 单行、残缺尾事件） |
| 用量与错误（FR-6.8） | ✅ token 计数双向映射（流式路径用 `stream_options.include_usage` 索取真实用量）；两个入口各自返回自己的错误信封；停因双向映射 | `TestMessagesStreamingTranslation`（7/2 token）、`TestOpenAIClientWithAnthropicOnlySource`（5/3/8） |
| 官方 SDK 冒烟（AT-6 类） | ✅ `scripts/sdk-smoke-anthropic.py`：非流式、流式、工具调用、路由头四项；两条路径（翻译 / 直通）各跑一遍全部 PASS | `make sdk-smoke` 同时跑 openai 与 anthropic 两个 SDK |
| `internal/sse` 补测（原 M2 遗留） | ✅ 8 个用例 | `internal/sse/sse_test.go` |

**M3 中发现并处理的问题**：Anthropic 要求内容块按 index 严格递增且必须先关闭再开启，而 OpenAI 的
delta 是无序拼接的。初版转换器在“文本块后接工具块”时漏发了一个 `content_block_stop`（流式测试
断言捕获），已修正为“开启新块前必然关闭旧块”。

**协议直通与翻译的实测证据（`scripts/demo.sh` 第 13/14 步）**：
同一份 Anthropic 请求，`protocols=["openai"]` 时上游命中 `/chat/completions`（翻译），
`protocols=["openai","anthropic"]` 时上游原生直通到 `/messages`（零损耗，`ping` 事件透传），
翻译路径的 `system` 提升、`tool_result` 拆分、`max_tokens` 必填、`tool_choice` 映射、
用量/停因映射与错误信封均经过 `internal/translate` 的 20 个用例覆盖（含 A2O 流式 11 个、O2A 流式工具调用、错误封装、反向映射、组装响应）。

**仍未实现**：`/v1/messages/count_tokens`（P2）、`budget_tokens`/thinking 块的转发（P2）、
客户端鉴权（FR-10 → M4）。

## 9. 下一步（M4）

1. 网关自身鉴权（FR-10）：`gw-` key（仅存 SHA-256）、per-key 模型白名单/速率/日额度、管理面独立鉴权。
2. 管理 API（FR-8）：源与密钥 CRUD、手动加模型、探测触发、池导出导入。
3. Web 控制台（FR-9）：无构建静态页 + `embed` 内嵌，Dashboard/源/池/策略/任务五屏。
4. 观测性收尾（FR-11）：Prometheus 指标（`/metrics`）、路由决策可按请求 id 查询。
5. 打包与部署（FR-12/M5 前置）：Dockerfile、systemd 单元、配置校验命令。
