# AGENTS.md — llm-freepool (Go)

本工作区（`/home/adu/install/llm-freepool`）是 **llm-freepool** 项目：从各 LLM 中转站
自动发现免费模型、实测可用性、放入模型池，并对外提供 OpenAI/Anthropic 兼容入口，
默认路由到最新的可用免费模型。

## 技术栈

| 项 | 值 |
|---|---|
| 语言 | **Go 1.27.1**（`go.mod` 声明 `go 1.27.1`） |
| 依赖 | **Go 侧零第三方依赖**（仅标准库）——引入依赖需有明确理由。**例外（D18）**：管理控制台是独立的 `web/` 工程，**构建它需要 Node**；`go.mod` 仍然一行不加 |
| 部署形态 | 单进程、单二进制（`bin/freepool`），控制台经 `go:embed` 编入其中，目标机无需 Go 也无需 Node |
| 工具链路径 | `/usr/local/go/bin`（已安装，见下方"环境"） |
| 状态 | **M0–M9 全部完成**（M5 见 `docs/M5.md`、M9 见 `docs/M9.md`）；剩余为可选增强：P2 协议特性，以及 `docs/M9.md` §5 列出的控制台侧建议 |

## 环境

```bash
export PATH=$PATH:/usr/local/go/bin     # 已写入 ~/.bashrc
go version                              # go version go1.27.1 linux/amd64
```

Go 1.27.1 已安装于 `/usr/local/go`（官方 tarball）。注意：`.bashrc` 只对**交互式**
shell 生效；脚本或 `bash -lc` 需自行加 PATH。

上游密钥通过控制台「抓取源」填写，或用 `freepool setkey` 写入加密存储（D23：密钥不再来自环境变量）。

## 目录结构

```
cmd/freepool/          服务与 CLI：serve / discover / probe / pool / check-key / init
cmd/mockupstream/     OpenAI 兼容 mock 中转站（零上游消耗演练流式与故障转移）
internal/anthropic/   Anthropic Messages 协议：wire 类型、解析、校验、错误信封
internal/translate/   OpenAI ↔ Anthropic 双向翻译：请求/响应/SSE/工具调用/用量
internal/catalog/     目录抓取、免费判定 R1–R5、端点统计、配额查询
internal/config/      config.json 加载、默认值、校验、环境变量覆盖
internal/account/     账户实体与口令哈希：PBKDF2-SHA256 210k、独立盐、弱口令拒绝（FR-14.1/14.2）
internal/journal/     append-only 轮转日志的文件机制：轮转/过期/torn line 容错/时间检索
internal/eventlog/    管理写操作审计流：journal 之上的类型层（FR-13.3、FR-14.11）
internal/routes/      路由决策：内存环 + 落盘请求轨迹（FR-13.4，7 天保留）
internal/pool/        池条目、状态机、请求统计、熔断、探测队列排序、列表查询（过滤/排序/分页，FR-13.6）、快照/恢复
internal/router/      候选打分与排序（FR-5.1）、源级熔断规避
internal/probe/       探测分级 L0/L1/L2、判定、逆退、每日预算
internal/upstream/    出站客户端：多 key 轮换、每源速率上限、不转发客户端凭证
internal/gateway/     OpenAI 入口、模型改写、SSE 透传、首字节前重试
internal/sched/       周期任务：互斥、手动触发、运行历史（内存 + 落盘 tasks.jsonl，FR-7.6）
internal/store/       原子写 + 备份轮转 + 损坏回退 + 紧凑/缩进编码
internal/state/       持久化接口（池/预算/配置/密钥的 load-save 接缝，FR-13.1）
internal/sse/         SSE 编解码（为 Anthropic 协议翻译预留）
docs/requirements.md  需求文档（FR-1~FR-12、NFR、数据模型、验收标准、决策记录）
docs/requirements-20260928.md
                       存储后端选型与账户模块调研（FR-13/FR-14 草案，待确认）
docs/requirements-20260929.md
                       M9 需求与决策记录：FR-15 全部条目、D14~D20、T19~T28 逐条实现说明
docs/DESIGN.md      设计说明：免费判定、探测预算、状态机、协议翻译、路由打分、熔断
docs/DEVELOPMENT.md 开发环境、构建、测试与验收、控制台开发、发布
docs/tech-spike.md    M0 技术验证报告与关键发现
docs/POLICIES.md     路由策略（虚拟模型）设计与实现记录
docs/SOURCES.md       接入新中转站指南（含 ModelScope 实测记录与适配器改动清单）
docs/DEPLOY.md        远程部署方案（交叉编译 + systemd、验证、运维、故障排查、加固）
docs/M5.md            打包、预检、压测与验收报告
docs/M9.md            M9 收尾报告：控制台重构（FR-15）
docs/REAL_ENV.md      接入真实客户端（Claude Code / Cline / SDK）指南
deploy/               systemd 单元、install.sh / verify.sh / setkey.sh
config.example.json   参考配置（`freepool init` 会生成同样内容）
scripts/demo.sh       M1 端到端演示（本地 mock，零上游消耗）
```

## 常用命令

```bash
make help       # 列出所有目标
make build      # 编译到 bin/
make test       # go test ./...
make race       # go test -race ./...
make vet        # go vet ./...
make fmt        # gofmt -l -w .
make demo       # 端到端演示（本地 mock，零上游消耗）
make acceptance # AT-1~AT-16、AT-19 验收套件（本地 mock，退出码=失败数）
make loadtest   # NFR-1 压测（网关附加开销 + 并发流），本地 mock
make check-config # 启动前配置/环境预检（错误则非零退出）
make docker     # 构建镜像并起 compose 编排
make init       # 生成 config.json
make discover   # 真实目录抓取（公开端点，不耗推理额度）
make probe      # 探测（受每日预算限制，消耗少量额度）
make pool       # 列出模型池（含 CALLS/OK%/p50）
make sdk-smoke  # 用官方 openai + anthropic SDK 打运行中的网关（先 make serve）
make check-key  # 查询上游配额（不耗推理额度）
make serve      # 起服务
```

## 开发约定（重要）

1. **写代码前先读 `docs/requirements.md` 对应 FR/NFR 条目**，实现时在注释里引用
   编号（现有代码即如此，例如 `// FR-5.9`、`// FR-3.2`）。
2. **测试是交付的一部分**：新增内部包/关键路径必须带 `_test.go`；涉及时序与并发
   的断言要**确定性**（参考 `internal/gateway/server_test.go` 的 gated mock：用信号
   串联两段，而不是 sleep 猜时序）。
3. **探测配额是第一约束**：探测默认走 L0/L1（零配额）；只有 L2 会花额度，且必须
   经 `Budget` 允许。**不要为了验证而真实调用上游模型**，优先用 `cmd/mockupstream`；
   `discover` 与 `check-key` 不耗推理额度，可以放心跑。
4. **上游错误分级**：网关侧网络故障（DNS/连接/TLS）**不得**降低模型健康状态
   （FR-5.9）。新增错误处理时先问"这是谁的错"。
5. **状态变更归探测所有**：请求路径只对 429/401/402 做即时反馈（`noteFailure`），
   其他状态迁移由 `pool.ApplyProbe` 统一处理，便于测试与推理。请求结果只进 `Entry.Stats`
   与熔断器（`pool.RecordOutcome`），不影响探测得来的健康计数。
6. **路由策略不可硬编码**：打分权重、惩罚、熔断阈值都从 `config.Policy` 流到
   `router.Weights` / `pool.BreakerPolicy`（见 `routingConfig`），改行为要改配置或默认值，
   不要在路由路径里写魔法数。
7. **加新源先读 `docs/SOURCES.md`**：`type` 通过 `catalog.KindForType` 只决定选哪个
   `catalog.Provider`；OpenAI 形状的源零代码可接。需要适配器时按能力实现 `Endpointer`
   （有 `/models/{id}/endpoints` 才实现）、`KeyInspector`（有配额端点才实现）、`SelfChecker`，
   **不要**做一个大接口。类型常量在 `catalog` 定义、`config` 别名引用，防止两套词表漂移。
   目录里混入的非 chat 条目必须在适配器里过滤掉。
8. **协议选择先看 `sources[].protocols`**：同协议一律直通（只改模型名），只有必要时才翻译；
   新增字段映射时同步补 `internal/translate` 的用例，并把无对应字段记入 dropped 日志。
9. **流式相关改动必须守住**：不得引入整体请求超时（会截断 SSE）；不得全量缓冲；
   不得在已向客户端写字节后重试（`commit()` 之后一律只记录并终止）。
10. **密钥只从环境变量读**，不出现在配置文件、日志、响应中
    （`upstream.Mask` 用于展示）；状态文件权限 0600。
11. **审计与轨迹只记元数据**：管理写操作经 `internal/admin` 的 guard 统一追加到
    `events.jsonl`（FR-14.11）；每个请求的路由决策经 `routes.Log.Record` 追加到
    `requests.jsonl`（FR-13.4）。**正文与凭证一律不入账**（FR-10.3），`actor` 是标签
    （`token`/`session`/`anonymous`）不是凭证。新增管理写路由**不需要**额外埋点，
    挂上 `write(...)` 就自动入账；新增**读**路由则不要顺手加审计——控制台每几秒轮询
    一次，会把真正的变更淹掉。**两者的落盘档位不同且不可互换**：审计每条 fsync
    （丢一条 = 丢一个"谁改了什么"的事实），请求轨迹缓冲后由 persist 任务落盘
    （fsync 一次就是一次磁盘往返，放在每个请求前会违反 NFR-1）。往 `Decision` 或
    `Event` 加字段前先问"这个值是不是客户端或上游能控制的"——`X-Request-Id` 与
    `Attempt.Error` 正是因此被限长并剥掉控制字符的。
12. **新增管理路由必须声明能力**：`read(能力, h)` / `write(能力, h)` 的第一个参数是
    编译期强制的（FR-14.6），且必须同时在 `internal/admin/capability_test.go` 的矩阵表
    里加一行——`go/parser` 会双向比对源码里的注册与那张表。**并且先问一句"这个能力现在
    真能执行吗"**：给了但无法执行的能力就是漏洞。
13. **能力分 own / all 两组，视图宽度由矩阵决定**：路由声明 own 能力（两个角色都有），
    处理器用 `s.seesEveryKey` / `s.seesEveryRequest` 决定列全部还是只列自己的。
    "能不能看全部"要留在 `roleCapabilities` 里，不要在处理器里写 `if role == admin`。
    越权一律 **404 且与"不存在"同一个 code**（403 会确认 id 存在）。
    **过滤必须下推，不能事后过滤**：`limit` 先 applied，事后过滤会给出残缺的页——
    自信的错误比明显不完整的更糟。环（`RecentWhere`）与磁盘（`Trace.Query`）共用
    `TraceFilter.Matches` 这一个谓词；`KeyIDs` 的 **nil（不限）与空（谁都不匹配）
    之分是承重的**，返回切片时永远用 `make([]string, 0, n)`。
14. **单文件单职责**，导出符号写 doc comment；错误信息用 `%w` 包装。
15. **改动控制台（`internal/web`）后要过浏览器验证**，不只是 HTTP 冒烟：渲染是否正常、
    控制台有无报错、网络请求有无失败。机器怎么接浏览器见**全局** `~/.config/opencode/AGENTS.md`
    （那是环境事实，不写进本文件）。
16. **开发控制台用 `make web-dev`**，不要单独 `npm run dev`：后者只起 Vite，控制台
    自己没有数据，于是每个 API 请求都会 ECONNREFUSED，而那条报错长得像前端 bug。
    `web-dev` 一并拉起网关与 Vite，state 走临时目录，不消耗上游额度。
17. **改前端先 `make web`**：控制台产物编进二进制，忘了重建就等于改了没生效。
    `make build` 只在 `web/src` 比 `internal/web/dist/index.html` 新时才跑 Vite，
    所以 `touch web/src/App.vue` 后 `make build` 一定会重建，而 Go-only 改动不会付出
    Vite 的代价。要强制重建用 `make force-web`。
18. **能力声明只写在 `web/src/gateway-access.json`**：Vue 运行时与
    `internal/admin` 的测试读同一份。把能力名写进组件的 `v-if` 就等于把 §3.2 的权限
    矩阵抄一份到前端，而没人会在矩阵变化时去改它。注意区分两个函数：**能力**判断用
    `can('pool:read')`，**动作声明**判断用 `allows('model-actions')`。传错一个是静默的
    ——`allows()` 收到能力名会走"找不到这个动作"的分支返回 `false`，于是控件对所有人消失。
19. **`internal/web/frontend_invariants_test.go` 守五条会静默坏掉的前端结构**：组件用了没
    import（渲染成未知标签，控件点不到）、`v-html` 里的 class 不在 `tokens.js` 的全局
    样式里（scoped 到不了，样式静默失效）、`toast(msg, true)` 旧签名（错误提示显示成普通
    提示且 4 秒消失）、`getElementById` 指向的 id 不存在、模板里的原生表单控件没有 `:id`
    （Chrome Issues 面板会把它们报成匿名字段，密码管理器与自动填充也会跳过）。**加组件或
    改模板前先看这个文件**——这五条每一条都真的发生过，症状都是"页面看起来正常"。
20. 改动后至少跑 `make fmt vet test`（重要改动加 `make race`）；兼容性改动加 `make sdk-smoke`；
    改动路由/协议/鉴权后加 `make acceptance`（AT-1~AT-16、AT-19），改动请求路径后加 `make loadtest` 复核 NFR-1。
21. **CLI 与服务共享状态目录**：服务在跑时，CLI 的 `discover`/`probe` 只改磁盘文件、不影响
    在服务的路由（CLI 会打印警告）。要改变运行中实例的行为，走管理 API / 控制台。
22. **README 只放面向用户的入口**：开发性内容（环境准备、构建、测试、版本发布、设计细节）
    一律移到 `docs/`（`docs/DEVELOPMENT.md`、`docs/DESIGN.md` 等），并在 README 的"文档"表
    列出；新增/改文档时同步更新 README 与本文件目录结构。

## 上游事实（写代码时的前提）

- OpenRouter 目录：`GET https://openrouter.ai/api/v1/models`（公开，无需 key），
  条目含 `id`/`created`/`context_length`/`pricing{prompt,completion,request}`/
  `architecture.input_modalities`/`supported_parameters`。
- 免费判定：`:free` 目录变体（R1）与价格全零（R2）是主力判据；实测 447 个模型里
  仅 25 个免费（22 个 R1、3 个 R2）。
- 免费模型配额是**账号级共享**且很小（免费档 20 请求/分、50 请求/日；充值
  ≥$10 后 1000 请求/日），因此**探测必须受预算约束**（FR-3.2），不得为验证乱打请求。
- 协议：OpenAI `/v1/chat/completions`；Anthropic `/v1/messages`（OpenRouter 两种都提供，
  故 FR-6.4 优先"原生直通"而非翻译）。
