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
| Anthropic `/v1/messages`、网关自身鉴权（`gw-` key）、Web 控制台 | ⏳ M3–M4 |

## 快速开始

```bash
# 0. 依赖：Go 1.27+（见文末），以及可选的上游密钥
export OPENROUTER_API_KEY=sk-or-v1-...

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
make sdk-smoke             # 另开终端前先 make serve；用官方 openai SDK 验证兼容性
```

## 命令

```
gateway                起服务（默认命令）
gateway discover       抓取目录并刷新池
gateway probe          探测池中模型、更新状态
gateway pool           列出模型池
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
| `sources[]` | `id`, `type`, `base_url`, `api_key_env`, `extra_api_key_envs`, `enabled`, `rpm_limit`, `free_rules` | 每源一份；**密钥只从环境变量读**，不写进配置文件 |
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
cmd/gateway/          服务与 CLI：serve / discover / probe / pool / check-key / init
cmd/mockupstream/     OpenAI 兼容 mock 中转站（零上游消耗演练）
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
scripts/sdk-smoke.py  官方 openai SDK 兼容性冒烟（AT-4/AT-5）
```

运行态文件（`state_dir` 下）：

```
state/pool.json        模型池（含健康史、请求统计、熔断状态；原子写，权限 0600）
state/budget.json      每源每日探测计数（UTC 零点重置）
state/backups/         每次覆盖前的带时间戳备份（默认保留 7 份）
```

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