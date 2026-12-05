# 具名路由策略（policy = virtual model）设计

> 状态：**已实现**（后端第 1–2 步、控制台第 3–5 步、文档第 6 步；实施记录见 §12）。
> 本文回答"现状是什么、要改成什么、怎么改、有哪些取舍"。
> 涉及 FR-4.6 / FR-4.7 / FR-5.1 / FR-5.2 / FR-8.5 / FR-14.6 / D8，并修正一条现存缺陷
> （`max_attempts` 改了不生效）。

## 0. 一句话

把"路由策略"从一个**匿名的全局单例**改成**具名集合**：策略名就是虚拟模型名，`auto` 是
默认策略的名字；客户端把 `model` 设成策略名，网关就用那套参数选模型。控制台新增策略
的创建/编辑，并把页面改成左侧配置、右侧接入代码的两栏布局。

---

## 1. 现状调研（事实，带位置）

### 1.1 后端只有一个匿名策略

- `config.Config` 只有一个 `policy` 对象（`internal/config/config.go:33`），
  字段为 `only_free` / `require_probe_pass` / `max_attempts` / `weights` / `penalties` / `breaker`。
- 路由器的 `Options` 也只有一组值（`internal/router/router.go:65`）：
  `Weights`、`OnlyFree`、`IncludeUnverified`、源级熔断阈值。
  `cmd/freepool/main.go:1674` 与 `cmd/freepool/ops.go:63` 在启动和配置热更新时把
  `cfg.Policy` 投影进去。
- **虚拟模型只有一个硬编码常量** `auto`（`internal/router/virtual.go:18`），
  `IsVirtual()` 判断的是"空名或 auto"，`VirtualModels()` 返回一个静态列表。
- `/v1/models` 把这份静态表放在最前（`internal/gateway/selector.go:66`），
  `owned_by="gateway"`、`created=0`、带 description（D8）。

结论：**策略与虚拟模型在概念上已经是一回事**（都只有 `auto`），只是没有名字、没有集合、
不能在运行时增加。

### 1.2 控制台里完全看不到 `auto`

`GET /admin/api/models` 只返回池条目（`internal/admin/resources.go:227` 起），
不含任何虚拟模型；`web/src` 里也搜不到 `auto`。所以：

- 客户端从 `/v1/models` 能看到 `auto`；
- 运维在控制台**任何一页都看不到它**，只能在 README 和请求追溯的 `requested_model` 里
  偶然撞见。

这就是"虚拟模型在页面上不可见、对用户造成困惑"的直接原因。

### 1.3 控制台的策略页是一张没有主体的表单

`web/src/pages/Policy.vue` 直接 `GET /admin/api/policy` 渲染一组字段，页面上：

- 没有"策略"这个概念，只有"路由策略"这个菜单名；
- 没有名称、没有列表、没有新建/删除；
- 混入了两类**部署级**设置：`breaker`（`pool.SetBreakerPolicy`，按池条目全局生效）与
  `probe`（探测预算/并发，与路由无关）；
- 没有告诉用户"改完以后客户端该怎么调用"。

### 1.4 顺带发现的缺陷：`max_attempts` 改了不生效

`gateway.Server.MaxAttempts` 只在启动时从配置取一次（`cmd/freepool/main.go:1692`），
`ops.ApplyConfig()`（`cmd/freepool/ops.go:38`）热更新了 router/prober，**没有更新它**；
而 `Routes()` 之后没有任何地方写这个字段。于是：

- 控制台保存 `max_attempts: 3` → config.json 写入了 3；
- 正在运行的进程仍然按旧值（默认 2）重试，直到重启；
- `GET /api/policy` 又会把 config 里的 3 读回来，界面显示"已保存"。

这次改造会把尝试次数收进策略、由 router 在每次请求时读取，顺便修掉它（且避免把
`Server.MaxAttempts` 变成运行期可写字段带来的数据竞争）。

### 1.5 已有的可复用件

| 需要的东西 | 现状 |
|---|---|
| 策略读写 | `GET/PUT /admin/api/policy`（`resources.go:703,725`），只提交改动过的组 |
| 能力声明 | `policy:edit`（仅管理员）、`pool:read`（两个角色） |
| 审计 | 写路由挂 `write(...)` 自动入 `events.jsonl` |
| 路由决策追踪 | `Decision.RequestedModel` 已经记录客户端请求的名字，策略名天然可观测 |
| 前端表单基件 | `BaseInput/BaseCheck/BaseSelect/BaseCard/BaseDialog` |
| 复制到剪贴板 | `Keys.vue`、`Users.vue` 各有一份三段降级实现（应提取） |
| 静态不变量 | `internal/web/frontend_invariants_test.go` 守 5 条 |

### 1.6 线上页面实测（2026-11-10，`123.57.151.189`，构建 `fe8d6d8`）

用浏览器打开 `#/policy`（已登录 admin），页面是**一张 1120px 宽的大卡片**，从上到下
依次是：开关与尝试 → 路由权重（5 列）→ 惩罚项（2 列，每个输入框被拉到约 700px 宽）→
熔断（4 列）→ 探测 → 保存。控制台无报错，5 个 `/api/*` 请求全 200。

具体问题（截图可直接复现）：

1. **页面上没有"策略"这个对象**：没有名字、没有列表、没有新建/删除。`auto` 不在这一页，
   也不在 `#/models`（那一页只有 23 条池条目，第 1–23 条，没有虚拟模型）。
   所以"虚拟模型对用户不可见"是**两个页面同时缺失**，不是某一页的渲染 bug。
2. **布局浪费**：主内容区是单列，宽屏下右侧约三分之一留白；"惩罚项"只有两个字段，
   却被 `auto-fit` 拉到满宽，看起来像两个备注框而不是两个数字。
3. **三类设置混在一起**：`only_free`/权重是**每策略**的，`熔断`是**部署级**的，
   `探测`是**探测任务**的；它们排成同一个表单，用户无法判断"我改的这一项影响谁"。
4. 页面没有告诉用户改完之后**客户端怎么调用**，也没有展示 `/v1/models` 里的名字。

这三条正是 §7 两栏布局要解决的；第 3 条对应 §7.2 的"全局设置"折叠区。

---

## 2. 目标与非目标

### 目标

1. `auto` 成为**默认路由策略的名字**，在控制台可见、可编辑、不可删除。
2. 可以创建/编辑/删除更多策略，**策略名 = 虚拟模型名**：
   `{"model": "vision"}` 就走 `vision` 那套参数。
3. 策略页重排为两栏：左 = 策略选择 + 配置，右 = 可直接复制的接入代码。
4. 改动即时生效，无需重启；写操作进审计。
5. `config.json` 向后兼容，旧控制台与线上已有的部署不需要迁移。

### 非目标（明确不做）

- **不按客户端 Key 限制可用策略**。Key 的 `model_allowlist` 仍然作用于"最终候选的
  ModelID"，不是作用于策略名。要限制"这个 Key 能用哪些策略"是另一个特性。
- **不做策略的重命名**。名字是客户端的 API 契约，改名等于破坏调用方；先做"复制 + 删除"。
- **不做每策略熔断**。熔断状态挂在池条目上、由 `pool` 全局持有，拆开是另一个工程。
- 不做策略的启用/停用开关（删除即下线；需要保留时留一个不用的策略即可）。

---

## 3. 概念模型

```
client: model = "<policy name>"   ──►   策略解析（名字命中策略集合）
                                         │
                                         ├─ 是 ──► 用该策略的 only_free / 权重 / 硬性要求
                                         │        在池里打分，选真实模型
                                         └─ 否 ──► 走"具名模型即钉住"路径（FR-4.8）

模型名来源（同一个词表，D8）：
  GET /v1/models 的 gateway/auto 条目
  POST /v1/chat/completions 的 model
  控制台策略页与模型池页
```

`auto` 的特殊之处只有三条：

1. 它永远存在，不能删除；
2. 客户端**省略 `model` 字段**等价于 `auto`（保持今天的行为）；
3. 它排在其他策略前面。

除此之外它就是一条普通策略。

---

## 4. 配置数据模型

### 4.1 JSON 形状（向后兼容）

保留现有 `policy` 字段作为 **`auto` 的定义**，新增 `policies` 数组放其余策略：

```json
{
  "policy": {
    "only_free": true,
    "require_probe_pass": true,
    "max_attempts": 2,
    "weights": { "...": "..." },
    "penalties": { "...": "..." },
    "breaker": { "...": "..." }
  },
  "policies": [
    {
      "name": "vision",
      "description": "需要读图的请求",
      "only_free": true,
      "require_probe_pass": true,
      "max_attempts": 1,
      "require_vision": true,
      "weights": { "...": "..." }
    },
    {
      "name": "long",
      "description": "长上下文",
      "min_context": 128000
    }
  ]
}
```

为什么不是把 `auto` 也塞进 `policies`：

- 零迁移：现有 `config.json`、`config.example.json`、`make init`、部署脚本全部不动；
- 单一事实：`auto` 只有一个存储位置，不会出现"`policy` 与 `policies[name=auto]`
  同时存在该信谁"的问题；
- 语义仍然成立：API 与界面把 `policy` **呈现为**策略列表的第一项，存储细节不外泄。

代价：`DELETE /policies/auto`、`PUT /policies/auto` 需要映射到 `policy` 字段
（一个 `if`，见 §6）。

### 4.2 Go 类型

```go
// Config
Policy   Policy        `json:"policy"`             // 默认策略 auto
Policies []NamedPolicy `json:"policies,omitempty"` // 其余具名策略

// Policy 增加每策略可用的硬性要求（对 auto 同样生效）
type Policy struct {
    OnlyFree         *bool            `json:"only_free"`
    RequireProbePass *bool            `json:"require_probe_pass"`
    MaxAttempts      int              `json:"max_attempts"`
    Weights          *WeightsConfig   `json:"weights"`
    Penalties        *PenaltiesConfig `json:"penalties"`
    Breaker          *BreakerConfig   `json:"breaker"` // 仅 auto 可写，见下

    // 新增：硬性要求。空/nil = 不加限制。
    RequireTools  *bool    `json:"require_tools"`
    RequireVision *bool    `json:"require_vision"`
    MinContext    int      `json:"min_context"`
    // Sources 是允许的源 id 白名单；空 = 全部源。
    Sources []string `json:"sources"`
}

type NamedPolicy struct {
    Name        string `json:"name"`
    Description string `json:"description,omitempty"`
    Policy                  // 匿名字段：JSON 里平铺
}
```

`breaker` 继续留在 `Policy` 里是为了兼容 `policy.breaker`；**具名策略带 `breaker`
一律在 `Validate()` 里拒绝**（错误信息直说"熔断是部署级设置，写在 auto 上"），
避免"看起来每策略可配、实际只有 auto 生效"的静默偏差。

如果不希望拼错一个字段就被 `DisallowUnknownFields` 拒绝，`NamedPolicy` 的匿名字段是
可行的（`encoding/json` 会平铺）；这一点要在 `config_test.go` 里钉住。

### 4.3 校验（`config.Validate`）

- `name`：`^[a-z][a-z0-9_-]{0,31}$`。不含 `/`、`:`、`.`，从而**不可能与真实模型 id 撞名**
  （OpenRouter 的 id 一定带 `/`），撞名时的行为因此是确定的：策略优先。
- 保留名：`auto`（已存在）、`free`、`free:newest`（退役名，`RemovedVirtual` 要能继续给出
  "请改用 auto"的 503）。创建这些名字 → 400。
- 唯一性（含与 `auto` 比较，大小写敏感）。
- 数量上限 32：模型列表是客户端下拉框，不是数据库。
- `description` ≤ 200 字符，单行（去掉换行）。
- `max_attempts` ∈ [1, 5]；`min_context` ≥ 0；权重/惩罚非负；`error_rate` ∈ [0,1]。
- `sources` 里的每个 id 必须在 `cfg.Sources` 中存在。

---

## 5. 路由层

### 5.1 新类型

```go
// internal/router/policy.go
const DefaultPolicyName = "auto"

// Policy 是一条已解析（effective）的具名策略。
type Policy struct {
    Name        string
    Description string

    Weights           Weights
    OnlyFree          bool
    IncludeUnverified bool
    MaxAttempts       int
    RequireTools      bool
    RequireVision     bool
    MinContext        int
    Sources           []string // nil = 任意源
}
```

`Options` 增加：

```go
type Options struct {
    ...
    // Policies 是策略集合，第一项是默认策略（auto）。
    // 为空时 normalise() 用 Weights/OnlyFree/IncludeUnverified 合成一个 auto，
    // 这样既有测试与只配置了 Weights 的调用方不需要改。
    Policies []Policy
}
```

`Policies` 是**只读快照**：`Update` 整体替换切片，元素不原地改。`Options()` 的浅拷贝
因此是安全的；在注释里写明这条约定（与今天的 `Weights` 同为值类型）。

### 5.2 解析

```go
// Policy 按名字查策略。"" 与 "auto" 都返回默认策略（客户端省略 model 的旧行为）。
func (r *Router) Policy(name string) (Policy, bool)

// Policies 返回有序副本，供 /v1/models 与控制台使用。
func (r *Router) Policies() []Policy
```

`Candidates` 的顺序改为：

1. `RemovedVirtual` → `NameRemoved`（不变）；
2. `Policy(requested)` 命中 → 用该策略的过滤与权重打分；
3. 未命中 → `candidatesForModel`（钉住路径，不变）。

第 2 步里，请求级 `Requirements` 与策略级硬性要求取**并集**：

```go
sel := pool.SelectOptions{
    OnlyFree:          pol.OnlyFree,
    NeedTools:         req.NeedTools || pol.RequireTools,
    NeedVision:        req.NeedVision || pol.RequireVision,
    NeedJSON:          req.NeedJSON,
    MinContext:        max(req.RequiredContext, pol.MinContext),
    IncludeUnverified: pol.IncludeUnverified,
}
```

`Sources` 非空时在打分前过滤（给 `pool.SelectOptions` 增加 `Sources []string`
是最小改动；也可以路由层过滤，但放进 `SelectOptions` 更靠近其它硬门控）。

`applyBreakers`、源级阈值保持取 `Options` 上的全局值，不随策略变化。

### 5.3 模型列表

`internal/gateway/selector.go`：

```go
for _, p := range s.Router.Policies() {
    list.Data = append(list.Data, modelListEntry{
        ID: p.Name, Object: "model", Created: 0,
        OwnedBy: virtualModelOwner,
        Description: p.Description, // 为空时给一句 "routing policy"
    })
}
```

`router.VirtualModels()/IsVirtual()` 删除，`VirtualAuto` 改为 `DefaultPolicyName`；
`removedVirtualNames` 保留。约 36 处测试引用需要跟着改（多数是 `VirtualModels()` →
`rt.Policies()` 或直接写 `"auto"`）。

池条目的 `only_free` 过滤仍按**默认策略**（今天的行为）。注意：`/v1/models` **只列策略名**，
不列真实模型（D22，FR-4.6），所以"池部分"已不存在——这条列表回答的是"客户端可以选哪些
路由策略"，而具体模型由网关决定。真实模型的清单在管理面 `GET /admin/api/models`。

### 5.4 每次尝试的上限（顺带修 1.4）

`attempt.go:67` 的 `min(s.MaxAttempts, len(cands))` 改为从当前策略取：

```go
limit := min(policyMaxAttempts, len(cands)) // policyMaxAttempts <= 0 时用 s.MaxAttempts
```

请求路径已经有请求的名字，`s.Router.Policy(req.Model)` 再查一次即可（读锁、map 查找）。
`Server.MaxAttempts` 退回"最后兜底值"，不再要求在运行期被写。

---

## 6. 管理 API

### 6.1 路由

```go
mux.HandleFunc("GET    /admin/api/policies",        read(CapViewPool,   s.handlePoliciesList))
mux.HandleFunc("POST   /admin/api/policies",        write(CapEditPolicy, s.handlePolicyCreate))
mux.HandleFunc("PUT    /admin/api/policies/{name}", write(CapEditPolicy, s.handlePolicyUpdate))
mux.HandleFunc("DELETE /admin/api/policies/{name}", write(CapEditPolicy, s.handlePolicyDelete))

// 兼容旧控制台与脚本：/policy 是 /policies/auto 的别名，不删。
mux.HandleFunc("GET /admin/api/policy", read(CapViewPool, s.handlePoliciesListOne)) // 旧形状
mux.HandleFunc("PUT /admin/api/policy", write(CapEditPolicy, s.handlePolicyPut))
```

`capability_test.go` 的矩阵要新增 4 行（读对两个角色开放，写仅管理员），
`TestEveryRouteDeclaresACapabilityAndIsInTheMatrix` 会强制这一点。

### 6.2 GET /admin/api/policies

```json
{
  "default": "auto",
  "policies": [
    {
      "name": "auto", "description": "gateway default: ...", "builtin": true,
      "only_free": true, "require_probe_pass": true, "max_attempts": 2,
      "require_tools": false, "require_vision": false, "min_context": 0,
      "sources": [],
      "weights": { "...": "effective 值" },
      "penalties": { "...": "effective 值" }
    }
  ],
  "global": {
    "breaker": { "...": "effective 值" },
    "probe":   { "...": "今天的 /policy.probe" }
  }
}
```

- 每个策略都回 **effective** 值（复用 `effectiveWeights/effectivePenalties` 的修复逻辑），
  前端照旧以 GET 为 diff 基线；
- `breaker` 与 `probe` 移到 `global`：它们作用于整个部署，不需要跟着策略切换；
- `builtin: true` 只对 `auto` 成立，前端据此禁用删除。

### 6.3 写操作

- `POST /policies`：`{"name":"vision","description":"...","copy_from":"auto"}`。
  `copy_from` 缺省 = `"auto"`；`"none"` = 用默认值。返回 201 + 新策略。
- `PUT /policies/{name}`：**沿用今天的 diff 语义**（顶层字段是"出现才写"，组内整块替换）。
  实现上把 `handlePolicyPut` 的主体抽成 `applyPolicyUpdate(dst *config.Policy, req policyUpdate) error`，
  `auto` 与具名策略共用。
- `DELETE /policies/{name}`：`auto` → 400 `cannot_delete_default`；未知 → 404。
- 所有写都经 `withConfig` → 落盘 → `ops.ApplyConfig()`，**即时生效**。
- 审计由 `write(...)` 统一记录；新增路由不需要额外埋点（AGENTS #11）。

### 6.4 错误码

| 情况 | 状态 | code |
|---|---|---|
| 名字不合法 / 保留名 / 重名 | 400 | `invalid_policy_name` |
| 未知策略 | 404 | `unknown_policy` |
| 删除 auto | 400 | `cannot_delete_default` |
| 校验失败 | 400 | `config_rejected`（沿用） |

越权仍由 guard 统一返回 403/404，不在处理器里判断角色。

---

## 7. 控制台

### 7.1 页面结构（两栏）

```
┌─ 路由策略 ────────────────────────────────────┬─ 接入代码（sticky）─────────┐
│ [auto 默认] [vision] [long]   [+ 新建策略]     │ [cURL][Python][TS][Anthropic]│
│                                               │ ┌──────────────────────────┐ │
│ 说明：…（description，可编辑）                  │ │ curl ...                 │ │
│                                               │ │  -H "Authorization: ..." │ │
│ 基本   [x] 只用免费模型  [x] 必须探测通过        │ │  model="auto"            │ │
│        [2] 最大尝试次数                        │ └──────────────────────────┘ │
│                                               │ [复制]   当前策略：auto       │
│ 硬性要求 [ ] 必须支持工具 [ ] 必须支持视觉       │                              │
│          [0] 最小上下文   [源白名单 多选]        │ 这条策略在 /v1/models 里：     │
│                                               │ gateway/auto                 │
│ 路由权重  最新 .35  成功率 .25 …                │                              │
│ 惩罚项    …                                    │                              │
│                                               │                              │
│ [保存] [放弃改动]   （3 处改动）                 │                              │
│                                               │                              │
│ ▸ 全局设置（熔断、探测）—— 对全部策略生效         │                              │
└───────────────────────────────────────────────┴──────────────────────────────┘
```

- 外壳 `max-width: 1120px`，两栏建议 `grid-template-columns: minmax(0,1fr) 380px`，
  `@media (max-width: 1100px)` 折成一栏（右栏落到下面，不隐藏）；
- 左栏收窄到约 700px 后，**每节按字段数显式给列数**，不要继续用 `auto-fit`：
  权重 5 项 → 3 列两行，惩罚 2 项 → 2 列，熔断 4 项 → 2 列。否则 700px 里塞 5 个数字框
  会重演今天"惩罚项被拉成两个备注框"的观感问题（§1.6 第 2 条）；
- 右栏 `position: sticky; top: var(--sp-4)`，滚动长表单时代码示例始终可见；
- 策略切换是本地状态，同时**写进 URL query**（`#/policy?name=vision`），
  模型池页的"查看策略"因此可以深链接；
- 未保存改动时切换策略 → `confirmDialog`（"当前改动尚未保存"），避免静默丢弃；
- "新建策略"用 `BaseDialog`：名称（实时校验 + 服务端 400 回显）、说明、"以 auto 为模板"
  复选框；创建成功后自动选中新策略。

### 7.2 字段分组与 diff 规则

现有 `SCHEMA` + `buildBody()` 的"顶层按组 diff、组内全发"规则保留（它解决的是
`WeightsConfig` 组内普通值被整块替换的问题，仍然成立），只做两件事：

1. 每个策略独立 hydrate/保存；
2. 表单里增加 `require_tools` / `require_vision` / `min_context` / `sources`；
   `breaker` 与 `probe` 移到"全局设置"，走 `PUT /policies/auto` 的对应组
   （服务端仍从 `cfg.Policy.Breaker` 与 `cfg.Probe` 读，接口形状不变）。

### 7.3 代码示例（右栏）

纯前端拼接，不请求后端；`base_url` 取 `location.origin + "/v1"`，因此：

- 本机 `http://127.0.0.1:8787/admin/` → `http://127.0.0.1:8787/v1`
- 线上 `http://123.57.151.189/admin/` → `http://123.57.151.189/v1`

密钥一律写占位符 `<你的网关密钥>` / `$GATEWAY_API_KEY`，**绝不读取或显示真实密钥**。
四个 tab：

| tab | 协议 | 内容 |
|---|---|---|
| cURL | OpenAI | `POST /v1/chat/completions` |
| Python | OpenAI | `openai` SDK，`base_url=...`，`model="<name>"` |
| TypeScript | OpenAI | `openai` SDK |
| Anthropic | Anthropic | `POST /v1/messages`，`model="<name>"`，`max_tokens` |

另有一个"流式"复选框，控制示例里是否带 `stream: true`（Anthropic 示例固定带，
它是该协议的常态）。复制按钮复用统一的三段降级：

- 新增 `web/src/clipboard.js`：`copyText(text): Promise<boolean>`；
- `Keys.vue` / `Users.vue` 里两份重复实现改为调用它。
  （当前两份都写了 `navigator.clipboard` → `execCommand` 的降级，第三份再抄一遍就是
  三处会各自坏掉的代码。）

### 7.4 模型池页：让虚拟模型可见

在 `Models.vue` 顶部加一张 `BaseCard title="路由策略（虚拟模型）"`：

| 名称 | 说明 | 标记 | 操作 |
|---|---|---|---|
| `auto` | 默认：最新可用免费模型 | 默认 · 仅免费 | 查看 / 编辑 |
| `vision` | 需要读图的请求 | 视觉 | 查看 / 编辑 |

数据来自 `GET /admin/api/policies`（`pool:read`，两个角色都能看）。
"查看 / 编辑"跳到 `#/policy?name=<name>`；没有 `policy:edit` 的人也能看到策略存在，
只是进入后表单不可保存（与今天策略页的只读表现一致）。

### 7.5 组件与不变量

- 只用现有基础组件；新表单字段继续走 `BaseInput/BaseCheck/BaseSelect`，自动满足
  `TestFormControlsAreNamed`（模板里的原生控件必须带 `:id`）；
- 不按角色分支：新建/删除按钮用 `can('policy:edit')`，与 `gateway-access.json` 的
  `policy-form` 动作一致；不新增能力名；
- `gateway-access.json` 的 `policy-form` 描述改为"路由策略的新建 / 编辑 / 删除"。

---

## 8. 测试计划

### 单元 / 包级

| 包 | 用例 |
|---|---|
| `internal/config` | `policies` 加载与默认值；名字非法/保留/重复；具名策略带 `breaker` 被拒；`sources` 引用不存在的源被拒；只写 `policy` 的旧文件行为不变 |
| `internal/router` | 策略名命中 → 用该策略的权重与过滤；未命中 → 钉住路径；`""`/`auto` → 默认；`RemovedVirtual` 仍报 `NameRemoved`；`Policies()` 返回副本；无 `Policies` 时合成 auto（既有测试不改） |
| `internal/router` | `require_vision` 策略只选视觉条目；`sources` 白名单只选指定源；`min_context` 生效；`only_free=false` 的策略能选到付费条目 |
| `internal/gateway` | `/v1/models` 列出全部策略、顺序 = 配置顺序、空池仍列出；策略名请求被改写成真实模型；未知策略名 → 404 `unknown_model`；`max_attempts` 取策略值（gated mock 数上游调用次数） |
| `internal/admin` | 四个新路由的 CRUD；GET 对 user 可见、写对 user 403；`auto` 删除被拒；未知策略 404；保存后 `Router.Policies()` 立即变化（不重启）；审计各写一条 |
| `internal/admin` | 权限矩阵新增 4 行 + 解析测试（自动） |

### 集成 / 验收

- `scripts/acceptance.sh` 新增 AT-17：
  1. 管理员建策略 `viatest`（`require_vision`）；
  2. `GET /v1/models` 里出现 `viatest`，`owned_by=gateway`；
  3. `POST /v1/chat/completions` 用 `model=viatest`，断言 `X-Gateway-Model` 是带视觉的 mock；
  4. 删除后同一请求 → 404 `unknown_model`。
- 浏览器验收（AGENTS #15）：策略页两种宽度（>1100 / <1100）各看一次；新建→编辑→保存→
  切换→删除全流程；控制台 0 报错、网络全 2xx；Issues 面板不再出现匿名字段。

---

## 9. 实施拆分（建议顺序）

1. ~~**配置与路由**（`config`、`router`、`cmd/freepool`）：类型、校验、策略解析、
   `/v1/models`、每策略尝试次数；此时没有任何管理接口，靠手写 config 验证。~~
   **已完成。**
2. ~~**管理 API**（`admin`）：四个路由、矩阵、审计、`ApplyConfig` 重建策略集合。~~
   **已完成。**
3. ~~**控制台·策略页**：两栏布局、策略选择、新建/删除、全局设置折叠。~~ **已完成。**
4. ~~**控制台·代码示例**：`clipboard.js`、四个 tab、URL 深链接。~~ **已完成。**
5. ~~**控制台·模型池页**：策略卡片。~~ **已完成。**
6. ~~**文档**：`docs/requirements.md` FR-4.6/4.7/5.x/D8 更新；
   `docs/REAL_ENV.md` 的模型列表；`README.md` 的调用示例补一句"策略名同样是合法 model"。~~
   **已完成。**

每步都可以单独跑 `make fmt vet test`，第 2 步后加 `make race`，第 4 步后 `make acceptance`。

---

## 10. 开放问题（需要拍板）

1. **名字字符集**：建议 `^[a-z][a-z0-9_-]{0,31}$`（32 字符上限，无 `/`/`:`/`.`）。
   是否允许中文或大写？允许它们不会提高可用性，却会让 `model` 字段在不同客户端里出现
   编码/大小写歧义。
2. **每策略硬性要求**（工具/视觉/最小上下文/源白名单）是否进第一版？建议进：
   没有它们，多条策略之间只差权重，用户很难感受到"策略"的意义。
3. **全局设置放哪**：建议作为策略页底部可折叠的"全局设置（熔断、探测）"，而不是单独一页；
   它们与策略同属路由配置，分开会让"我改的是哪个"更容易搞错。
4. **删除策略后的旧客户端**：请求会落到"具名模型"路径并得到 404 `unknown_model`。
   是否需要更明确的 503 + `replacement="auto"`（类似退役虚拟名）？建议**不要**：
   删除是运维的显式动作，把请求静默改道到 auto 会掩盖调用方还在用旧名字。
5. **是否要"策略启用/停用"**：建议不做，删除即可；需要灰度时先建新名字、迁完再删旧名字。

---

## 11. 风险

| 风险 | 影响 | 缓解 |
|---|---|---|
| 旧二进制读到含 `policies` 的配置 | 启动失败（`DisallowUnknownFields`） | 部署说明写清顺序：先升级再建策略；回滚前删掉 `policies` 字段 |
| 策略名与真实模型同名 | 策略优先，真实模型不可直接点名 | 校验禁止 `/`/`:`/`.`，从根上排除 |
| 策略数量膨胀 | `/v1/models` 变长、客户端下拉框变吵 | 上限 32 + 模型池页只展示名称与说明 |
| 每次请求多一次策略查找 | 可忽略的增长 | 读锁 + map；比一次池遍历便宜得多 |
| `Policies` 切片被并发改 | 数据竞争 | `Update` 整体替换、元素只读；`-race` 覆盖 |

---

## 12. 实施记录（第 1–2 步，2026-11-11）

实现过程中定下的、与上文略有出入的细节，避免后来者按旧文字找代码：

1. **`auto` 永远存在，即使用配置里没有它。** `router.normalise` 在策略列表缺少
   `auto` 时补在最前。理由：省略 `model` 会解析到 `auto`（FR-4.7），没有它的
   router 会拒绝每个尚未选名的客户端。`cmd/freepool.buildPolicies` 仍然显式把
   `auto` 放在第一个，补充逻辑只是兜底。
2. **`PUT /admin/api/policies/auto` 是 `/admin/api/policy` 的完整替代。** 它同时接受
   `breaker` 与 `probe`（都只对 `auto` 生效）；具名策略收到这两块分别返回
   `config_rejected` / `invalid_body`。新控制台只需要一个保存端点。
3. **具名策略多了 `description` 写入**（`PUT /policies/{name}`），这样编辑页不必为了
   改一句说明再发明一个端点。空名、保留名、重名在处理器里先行拒绝
   （`invalid_policy_name`），其余字段交给 `config.Validate`（`config_rejected`）。
4. **`copy_from` 可以是任意现存策略名，`"none"` 表示工厂默认值**；未知来源返回 400
   `unknown_policy`。复制是深拷贝：两个策略不共享 `Weights`/`Penalties`/`Sources`。
5. **保留名表只列 `auto` 与 `free`。** `free:newest` 无法写成策略，因为名字文法
   不允许 `:`；把它留在表里等于留一段永远不会执行的分支。
6. **管理写操作现在是事务性的。** `cmd/freepool` 的 `updateConfig` 改为
   `cfg.Clone()` → mutate → `Validate()` → 才替换 live 配置。此前处理器先改 live
   config 再校验（或压根不校验），一次被拒绝的保存会在内存里留下半成品。
   `config.Clone` 负责深拷贝所有可变容器，并有测试守着。
7. **`router.Policy(name)` 不做拷贝，`Policies()` 做。** 前者在请求路径上（只为读
   `MaxAttempts`），每次分配一个 `Sources` 切片不值得；返回的切片是只读视图。
8. **源 id 与策略名是两个命名空间。** 校验重名时只和策略比；一个源叫 `a`、
   一个策略也叫 `a` 是合法的。

测试落点：`internal/config/policies_test.go`、`internal/config/clone_test.go`、
`internal/router/virtual_test.go`、`internal/gateway/policy_models_test.go`、
`internal/admin/policies_test.go`。`make fmt vet test`、`make acceptance`、
`make loadtest` 均通过。

---

## 13. 实施记录（第 3–6 步，2026-11-11）

1. **策略页是"左配置 + 右代码"，右侧 sticky。** 代码示例纯前端拼接，只读
   `window.location.origin`，不请求 `/admin/api/keys`，也不把任何真实密钥写进 DOM——
   示例里的密钥永远是 `<你的网关密钥>`。base_url 之所以取 `location.origin` 而不是配置：
   控制台本身就在网关的 origin 下，开发时（Vite 代理）也与生产一致。
2. **保存语义照抄旧页面的两条规则**（顶层按组 diff；组内任何叶子变了就整组发）。
   表单上不显示的 `target_latency_ms` / `recent_fail_window_seconds` /
   `breaker.probe_window_seconds` 从 GET 的 effective 值原样带回，否则整组替换会把它们
   清零。`description` 只在具名策略上可编辑：`auto` 的说明是内置的，后端会拒绝。
3. **全局设置折叠区编辑 `breaker` + `probe`，但保存走 `PUT /policies/auto`。**
   两者是部署级设置，服务端只接受挂在默认策略上；把它们放在策略选择器之外，是为了
   让人一眼看出"这一块不随策略切换"。
4. **未保存改动会拦三次**：切换策略、新建、删除。拦截用的是 `confirm.js` 的对话框，
   不是原生 `confirm()`。删除的正文明确写着"仍在用这个名字的客户端会开始收到
   unknown_model；不会自动改投 auto"——这是服务端的行为，界面不该说得比它更乐观。
5. **`clipboard.js` 收走了第三份复制实现。** 明文 HTTP 下 `navigator.clipboard`
   不存在，三段降级此前在 `Keys.vue` 与 `Users.vue` 各抄一遍，策略页的代码示例差一点
   成为第三份。第三段（选中内容让人按 Ctrl+C）是唯一在所有环境都成立的办法，
   所以调用方拿到 `false` 时要提示"已选中，请按 Ctrl+C"，而不是"复制失败"。
6. **顺手修掉 `BaseSelect` 的多选回显缺陷。** 它原来把 `modelValue` 绑到
   `<select :value>`，而 Vue 的做法是 `el.value = value`；`<select multiple>` 的 value
   是字符串，数组会变成 `"a,b"`，匹配不到任何 option——**已保存的多选项一个都不显示**。
   `Sources.vue` 的协议多选早就有这个隐患；新的源白名单会让它变成"打开一次、保存一次
   就把白名单清空"。现在每个 `<option>` 用 `:selected` 判断，单选/多选同一套。
7. **模型池页的策略卡片只读、不轮询。** 它回答的是"客户端能填哪些 model"，所以放在
   表格**上方**；徽标表示"这项要求被打开了"，不表示池里一定有满足它的模型，卡片底部
   写明了这一点。没有 `policy:edit` 的人仍然看得到卡片（`pool:read` 就够），链接文案
   从"编辑"变成"查看"，指向同一个深链接 `#/policy?name=<name>`。
8. **`gateway-access.json` 只改了 `policy-form` 的 label**（"路由策略的新建 / 编辑 /
   删除"）。没有新增能力：查看策略仍是 `pool:read`，改动仍是 `policy:edit`。
9. **`scripts/web-dev.sh` 的一个 macOS bash 3.2 坑**：`$STATE_DIR，日志` 里的全角逗号
   会被当成变量名的一部分，`set -u` 下报 `STATE_DIR<garbage>: unbound variable`。
   第一次真正走到"启动网关"分支才暴露（此前总是复用已运行的实例）。改成 `${STATE_DIR}`。
10. **浏览器验证**：本机 chrome-devtools MCP 以 `--autoConnect` 启动，只认默认 profile
    的 `DevToolsActivePort` 或 `127.0.0.1:9222`，两者在本机都不可用；改用同一个 Chrome
    的调试端口直接驱动（CDP），跑真实渲染、真实 console 与网络。43 条断言覆盖：
    默认策略可见、脏标记、保存/重载、全局设置、新建（视觉+上下文+源白名单）、多选
    回显、切换拦截、删除、四个代码 tab、复制反馈、模型池卡片与深链接；console 0 错误、
    网络 0 失败。截图保存在会话临时目录，不入库。
