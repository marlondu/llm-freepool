# 接入一个新的 Source（中转站）

本文说明如何把一个新的 LLM 中转站接入网关。以 **ModelScope API-Inference** 为完整实例，
其结论全部来自 2026-09-22 对该站点的实测。

---

## 1. 决策路径

```
新中转站
   │
   ├─ 有没有 OpenAI 形状的 GET {base_url}/models？
   │     └─ 有 ──> 只改配置（§2），零代码
   │
   └─ 目录形状不同 / 需要额外能力（过滤、自检、L1 统计）
         └─> 加一个 catalog 适配器（§3）
```

**关键事实**：`type` 字段本身**不改变抓取方式**。`discoverSource` 通过
`catalog.KindForType(type)` 只选一个 `catalog.Provider`；除 `modelscope` 外的所有类型都走
"OpenAI 形状的 `GET {base_url}/models`"这一条路径。所以 `type: openai_compatible` 的源
零代码即可接入，`type` 只额外影响两件事：

| 影响面 | 位置 |
|---|---|
| 是否直通 Anthropic 协议 | `config.Source.EffectiveProtocols()` |
| 选哪个目录适配器 | `catalog.KindForType()` |

---

## 2. 只改配置（最常见）

```json
{
  "id": "modelscope",
  "name": "ModelScope API-Inference",
  "type": "modelscope",
  "base_url": "https://api-inference.modelscope.cn/v1",
  "api_key": "modelscope",
  "protocols": ["openai"],
  "rpm_limit": 10,
  "weight": -0.5,
  "free_rules": {
    "assume_all_free": true,
    "exclude_id_patterns": ["-Image", "Embedding", "rerank"]
  }
}
```

`type: modelscope` 会用内置的非 chat 过滤规则；如果写成 `openai_compatible`，则需要自己
把 `exclude_id_patterns` 写全（内置默认值只在 modelscope 适配器里生效）。

> **Responses 不需要源侧任何改动**：`POST /v1/responses` 一律翻译成 Chat Completions
> （Anthropic-only 的源再多一跳），所以只要 `protocols` 里含 `openai` 或 `anthropic`，
> 该源就能服务 Responses 客户端。`protocols` 里没有 `responses` 这个取值，也不要加。

配好密钥后三步自检：

```bash
# 密钥只存名字，值加密进 <state_dir>/secrets.json（D23）
printf 'sk-...' | freepool setkey -config config.json -source modelscope -name modelscope -value -
freepool check-config -config config.json      # 配置与凭据预检（不联网）
freepool check-key    -config config.json      # 源自检（不耗推理额度）
freepool discover     -config config.json      # 抓目录（不耗推理额度）
freepool probe        -config config.json      # 探测（受每日预算限制）
```

> **服务在跑时不要用 CLI 改状态**：CLI 只改磁盘文件，运行中的服务只写不读。改运行中实例
> 走管理 API / 控制台（`POST /admin/api/models/probe`、`/admin/api/tasks/run`）。
> CLI 会在检测到活着的持有者时打印警告。

---

## 3. 加一个 catalog 适配器

当目录不是 OpenAI 形状、或需要"抓取 + 归一化 + 过滤"的特殊处理时。

### 3.1 要改的文件

| 文件 | 改动 |
|---|---|
| `internal/catalog/provider.go` | 定义 `Provider` / `Endpointer` / `KeyInspector` / `SelfChecker`、`Kind`、`KindForType()`、新类型常量 |
| `internal/catalog/<site>.go` | 新适配器：实现 `Provider`，按需实现 `Endpointer`（有 L1 统计才实现）、`KeyInspector`（有配额端点才实现）、`SelfChecker` |
| `internal/config/config.go` | 类型常量（**别名 catalog 的常量**，防止两套词表漂移）、`validSourceType()`、需要的新 `free_rules` 字段 |
| `internal/catalog/free.go` | 只有在需要**新的免费判据**时才动（如 R6） |
| `cmd/freepool/main.go` | 无需改：`discoverSource` 与 `check-key` 已通过 `KindForType` 走工厂 |
| `internal/probe/probe.go` | 无需改：`probeL1` 用类型断言判断适配器是否支持 L1 |
| `cmd/freepool/ops.go` | 无需改：管理面"源自检"复用同一套 `SelfChecker` / `KeyInspector` 逻辑 |

### 3.2 能力接口（按需实现，别做一个大接口）

```go
// 必做：列目录
type Provider interface {
	ListModels(ctx context.Context) ([]Model, error)
	Name() string
}

// 可选：有 /models/{id}/endpoints 才实现。实现它 = 探测可以走免费的 L1
type Endpointer interface {
	ListEndpoints(ctx context.Context, modelID string) (Endpoints, error)
}

// 可选：有配额端点（OpenRouter GET /key）才实现
type KeyInspector interface {
	GetKey(ctx context.Context) (KeyInfo, error)
}

// 建议：抓取型自检，不得消耗推理额度
type SelfChecker interface {
	SelfCheck(ctx context.Context) (SourceCheck, error)
}
```

`SelfCheck` 的 `SourceCheck.CredentialVerified` 必须诚实：目录公开的站点**无法**在不花额度的
前提下验证密钥，此时应返回 `false` 并在 `Detail` 里说明（FR-3.2 优先于"自检好看"）。

### 3.3 关键实现约定

1. **非 chat 条目必须过滤**：目录里混入 embedding / 图像 / rerank 模型时，它们会占掉探测
   预算且每次探测必然失败。过滤发生在适配器的 `ListModels` 里，用 `filterModels()`。
2. **缺价格 ≠ 免费**：`isZeroPrice("")` 返回 false 是**故意的**——缺失的价格不能放宽池子。
   目录无价格的自助站必须显式声明 `assume_all_free`（R6）或用 `allowlist`（R5）。
3. **不加整体请求超时**：适配器只做目录请求，超时走 `Options.HTTP` 的 `Timeout`。
4. **不要为验证真实打上游**：优先 `cmd/mockupstream`；`discover` 与 `check-key` 不耗额度，
   可以放心跑（NFR：探测配额是第一约束）。

### 3.4 测试要求

`internal/catalog/<site>_test.go` 用 `httptest` 固定响应，至少覆盖：

- 非 chat 条目被过滤；
- 无价格时默认判为**非**免费（防止误放宽）；
- 声明 `assume_all_free` 后判定为 R6，且 **denylist 仍然优先**；
- 适配器 **不实现** 它不该实现的能力（例如无 L1 的站点不能实现 `Endpointer`，否则 404 会被
  记成探测失败）；
- `SelfCheck` 在 4xx/5xx 时返回错误，且不宣称验证了密钥。
- `internal/config/config_test.go` 补类型校验与 `EffectiveProtocols()` 断言。
- 跨包一致性：`config.TypeX == catalog.TypeX`（防止两套词表漂移）。

---

## 4. 完整实例：ModelScope API-Inference

### 4.1 实测结论（2026-09-22）

| 探测项 | 结果 | 含义 |
|---|---|---|
| `GET /v1/models` | 200，**无鉴权也返回**（公开目录） | 抓取不需要密钥；密钥只在推理时用 |
| 目录字段 | 只有 `id` / `object` / `owned_by` / `created` | **无 pricing、无 context_length、无 architecture** |
| 目录条目 | 35 条，其中 2 条为 `*-Image-Edit` | 非 chat 条目需过滤，实际入池 33 |
| `GET /v1/models/{id}/endpoints` | 404 | 无 L1 → 每次探测都**花额度**（L0 → L2） |
| `GET /v1/key` | 404 | OpenRouter 式配额自检不可用 → 用目录自检 |
| Anthropic `/v1/messages` | 无 | `protocols` 只能是 `["openai"]` |
| 免费性质 | **每日赠送额度**（Magicube 币，按次扣 0.5–2，当天清零） | 不是"零价格"，是"额度内免费" |
| 列表可信度 | 有超报：列表里的 `MiniMax/MiniMax-M3`、`moonshotai/Kimi-K3` 实测返回 `no provider supported` | 列表不可信，**探测才是准入依据** |

### 4.2 由此产生的实现

| 现象 | 实现 |
|---|---|
| 目录无价格 | 新规则 **R6 `source_free_tier`**（`free_rules.assume_all_free`），优先级在 allowlist 之后、R1 之前；denylist 永远最高 |
| 混入非 chat | `modelScopeProvider` 内置 `embedding` / `-image` / `image-` / `rerank` 等默认过滤，`exclude_id_patterns` 可追加、不可取消 |
| 无 L1 | 适配器**不实现** `Endpointer` → `probeL1` 直接返回不确定 → 落到 L2，**不会把 404 记成失败** |
| 无 `/key` | 适配器**不实现** `KeyInspector`；`check-key` 与"源自检"回退到目录自检 |
| 额度按天清零 | `probe.daily_l2_limit_per_source` 是第一约束（实测 3 个模型的探测耗时 1.25s、全部通过） |

### 4.3 实测验证记录

```
check-key : modelscope  catalog=35 usable=33 credential_verified=false
discover  : free_models=33  inserted=33     （2 条图像模型被过滤）
probe     : considered=33 probed=3 skipped_budget=30 verdicts: pass=3   （L2，真实 200）
serve     : POST /v1/chat/completions -> 200  X-Gateway-Source: modelscope
            X-Gateway-Model: deepseek-ai/DeepSeek-V4.1-Flash  usage={31,4,35}
```

---

## 5. 免费语义：零价格 vs 免费额度

池条目的 `free_evidence` 现在有两种含义，路由与告警应按此区分理解：

| 证据 | 含义 | 超额时 |
|---|---|---|
| `R1`/`R2`/`R3` | **价格为零**（真免费） | 不会扣费 |
| `R6:source_free_tier` | **额度内免费**（按次扣赠送额度） | 额度耗尽后请求失败（402/429），由熔断与故障转移兜底 |

`R6` 的诚实边界：它是**运维对该源的声明**，不是推断。所以

- `denylist` 仍然优先（可以排除个别想避开的模型）；
- 探测仍然决定可用性（`policy.require_probe_pass`）；
- **每日 L2 预算**是真正的刹车（FR-3.2）——这是把"免费额度型"源接入后唯一必须复核的配置。