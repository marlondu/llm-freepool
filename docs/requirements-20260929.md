# 需求调研：管理控制台重构（Vue + 独立 web 项目）（2026-09-29）

> **文档性质**：调研 + 初始需求，**不是实现计划**。目的是把"换成 Vue、独立编译、
> 换一套视觉"这个诉求背后的真实约束、实测数字与取舍写清楚，供决策后再拆实现任务。
> 所有"实测"数据取自本地（Node v22.22.0 / npm 11.15.0，registry `registry.npmmirror.com`）
> 与远端 `admin@112.126.66.21`（本文写作时运行 `18e7757`）。
> 编号接续 `docs/requirements-20260928.md`（FR-13 / FR-14），新增 **FR-15**。

---

## 0. 结论速览

| 议题 | 结论 |
|---|---|
| **要不要换 Vue** | 换。但要分清两件事：**"页面简陋"是设计问题**，"换框架"是维护性问题。<br>换框架不解决设计问题——它只是让设计问题变得好改。两者一起做，且**设计先行**：先把设计系统与页面结构定下来，再把现有功能搬过去 |
| **框架代价有多大** | **实测很小**：`npm install` **10.8s**、node_modules **39MB**、`vite build` **0.85s**、`dist/` **100KB**（gzip 35KB）。当前二进制 12.4 MB，**+0.1 MB 可忽略** |
| **Go 侧要改什么** | **只改一处**：embed 源从 `assets/*` 换成 `dist`。资源服务**零改动**——实测 Vite `base: '/admin/'` 生成的 `/admin/assets/index-<hash>.js` 正好是现有 `StripPrefix` + `http.FileServer` 已经在服务的路径 |
| **真正的代价** | **构建期**：`go build` 在 embed 目录不存在时**直接失败**（实测 `pattern assets/*: no matching files found`）。所以 `make build` 必须先跑 web 构建，clean checkout 需要 node。**运行期与部署期不增加任何依赖** |
| **T14 的不变量** | **必须保住**。能力声明从 HTML 的 `data-cap` 属性抽到 **一个数据文件**，Vue 组件与 Go 测试读同一份。这是这次重构最容易改坏的东西 |

> 2026-09-29 运维方已确认四项决策（Q1~Q4，见 §5），§6 决策记录 D14~D19 生效，
> 任务拆解见 **§8（M9，10 个任务）**。

---

## 1. 现状基线

### 1.1 现有控制台

| 项 | 值 |
|---|---|
| 代码量 | `app.js` **740 行** + `index.html` **229 行** + `styles.css` **125 行** = **1094 行** |
| 构建 | **无**。纯手写 HTML/CSS/JS，运行时 `textContent`/`innerHTML` 拼 DOM |
| 外部依赖 | **零**。无 CDN，无构建产物，离线可用 |
| 能力门 | 28 处 `data-cap="..."` 静态属性（`index.html`） |
| 轮询 | `setInterval(..., 5000)` 单定时器，切 tab 时重建 |
| 页面 | 8 个 tab：总览 / 抓取源 / 模型池 / API Keys / 路由策略 / 任务 / 请求追溯 / 用户 |

**结构性缺陷**（不是"简陋"这么笼统）：

1. **拼字符串生成 DOM**。`app.js` 里 `table()` 接受**已拼好的 HTML 片段数组**，
   意味着每一处插值都要手动 `esc()`。漏一处就是一个 XSS。
   现有代码里 `esc()` 确实到处都在用，但这是**靠人记的**，不是靠类型的。
2. **状态散在 DOM 里**。表单值靠 `$("#id").value` 现取现用，tab 切换状态靠 CSS class。
   没有任何一处能回答"当前这个页面有哪些字段是脏的"。
3. **零组件抽象**。8 个 tab 各自 `innerHTML = ...` 覆盖同一个容器；
   表格、按钮、表单控件样式**在 HTML 和 JS 里各写一遍**。
4. **样式靠 `!important` 式的补丁**。`styles.css` 125 行里有一批针对具体 id 的规则，
   加一个页面就要改 CSS。

### 1.2 T14 建立的不变量（重构中最容易被改坏的东西）

M7 的 T14 不是"做了个 UI"，它是**把权限矩阵接到了前端**。7 组 `internal/web` 测试 +
2 组 `internal/admin` 测试守着其中 8 条不变量。**重构后这些必须继续成立**：

| 不变量 | 现有机制 | SPA 化后 |
|---|---|---|
| 每个 tab 声明所需能力 | `index.html` 的 `data-cap` | **改为读数据文件**（§3.3） |
| 每个表单要么被闸住、要么写明为何不需要 | `index.html` 的 `<form data-cap>` + `gatedForms`/`openForms` 两张表 | 同上 |
| 标记里的能力名**服务端真的存在** | `admin` 侧交叉检查 grep `index.html` | 同上 |
| 至少一个 tab 对 `user` 隐藏 | 同上 | 同上 |
| 禁止在调用者角色上分支 | grep `app.js` 里的 `me.role ==` | **改为 grep `web/src/`** |
| 密钥归属过滤不在前端做 | grep `app.js` 里的 `.filter((k) =>` | 改为 grep `web/src/` |
| 控制台靠 `/session` 学习"必须改密" | grep `app.js` 里的 `api("/session")` | 改为 grep `web/src/` |
| 脚本引用的每个 id 真实存在 | 交叉比对 `app.js` 与 `index.html` | **消亡**（SPA 无静态 id），无对应物 |
| 资产能从 `/admin/` 取到且不被缓存 | HTTP 冒烟 | 保留（改指 `dist`） |

**最后一条是唯一的净损失**，本文档明说，不用别的测试假装覆盖。

### 1.3 硬约束

| 约束 | 现状 | Vue 化后 |
|---|---|---|
| **单静态二进制** | `CGO_ENABLED=0`，一个文件装完 | **保持**（`go:embed` dist，见 Q1） |
| **Go 侧零第三方依赖** | 仅标准库 | **保持**。`go.mod` 一行不加 |
| **目标机零工具链** | `install.sh` 只装预编译二进制 | **保持**（远端实测**无 node/npm**） |
| **离线可用** | 无 CDN | **保持**（实测 Vite 产物外部引用 **0**） |
| **密钥只从环境变量读** | 与前端无关 | 保持 |

---

## 2. 技术调研（全部实测）

### 2.1 数字

| 项 | 实测 | 备注 |
|---|---|---|
| `npm install`（vue 3.5.43 / vue-router 4.5 / vite 6.4.3 / @vitejs/plugin-vue 5.2） | **10.8s**，`node_modules` **39MB** | registry `registry.npmmirror.com` 可达 |
| `vite build` | **0.85s**（24 modules） | 真实项目 module 数会高一个量级，估 2~4s |
| `dist/index.html` | **216 B** | |
| `dist/assets/index-<hash>.js` | **89.5 KB**（gzip **35.0 KB**） | 最小应用（vue + vue-router + 2 路由） |
| `dist/` 合计 | **100 KB** | 二进制 12.4 MB → **+0.1%** |

### 2.2 陷阱一：`go build` 在 dist 缺失时**直接失败**

```
$ go build ./...
main.go:8:12: pattern assets/*: no matching files found
```

这是本次重构**唯一的硬性新约束**。后果：

- `make build` 必须先跑 `make web`，两者串起来；
- clean checkout 上跑 `go build ./...`（例如 `go test ./...`、IDE 的 gopls）**会失败**，
  除非先 `make web`；
- 解决：**`web/dist/` 提交进 git**（约 100 KB，且**只提交构建产物、不提交 `node_modules`**），
  或者用一个占位文件保证 pattern 匹配得上。**建议提交 dist**，理由见 §6 D17。

### 2.3 产物形态：Go 侧**零改动**即可服务

Vite 配 `base: '/admin/'` 时产物：

```html
<script type="module" crossorigin src="/admin/assets/index-Ci3UO8wg.js"></script>
```

而现有 `internal/web/web.go` 的 handler 就是 `StripPrefix("/admin")` + `http.FileServer`。
实测（真的 `//go:embed dist` + 现有 handler 形态）：

| 请求 | 结果 |
|---|---|
| `/admin/` | 200 `text/html; charset=utf-8` |
| `/admin/assets/index-<hash>.js` | 200 `text/javascript; charset=utf-8` |

`go:embed dist` 对**嵌套目录**也正常（实测），所以未来加 `fonts/` 不需要改 pattern。

### 2.4 陷阱二：路由方式

实测现有 handler 对 `/admin/` 下任何未知路径返回 **Go 的裸 404**，不回 `index.html`：

```
/admin/keys   → 404  "404 page not found"
```

- **history 模式**需要服务端加 SPA 回退 + 补一条测试；
- **hash 模式**（`#/keys`）**服务端零改动**。已选 hash（Q3）。

### 2.5 陷阱三：`internal/web/web_test.go` 依赖构建产物路径

现有测试 `readAsset("index.html")` 读的是 `assets/index.html`。Vue 化后 index.html 在
`web/dist/`，**由构建生成、可能不存在**。这处不改会在 CI 上以"测试失败但代码没错"的形式
炸掉，且新人很难定位。必须作为**独立任务**处理（§8 T27）。

---

## 3. 方案

### 3.1 目录布局

```
web/                            独立 web 项目（不进 Go module）
  package.json                  vue / vue-router / vite / @vitejs/plugin-vue
  vite.config.js                base: '/admin/'
  src/
    gateway-access.json         能力声明（唯一来源，见 §3.3）
    main.js                     应用入口：路由表 + 能力门挂载
    api.js                      唯一的 fetch 封装（CSRF、错误信封、401 降级）
    stores/                     session（/session 结果）、toast
    components/                 设计系统的基础组件
    pages/                      8 个页面
  dist/                         构建产物 → go:embed（提交进 git）
internal/web/
  web.go                        embed 源：assets/* → dist
  web_test.go                   测试迁移（§8 T27）
```

`web/` **不放进 `go.mod` 的包树**（它没有 Go 文件，Vite 也不需要）。

### 3.2 构建流水线

```
make web    → cd web && npm ci && npm run build      （需要 node）
make build  → make web && go build ...               （保证 embed 目录存在）
make test   → make web（若 dist 缺失）&& go test ./...
```

`make build` 依赖 `make web` 是**必须的**（§2.2），不是为了统一入口。
`node_modules` 进 `.gitignore`；`web/dist/` **进** git。

`install.sh` **不需要改**：dist 已在二进制里（Q1）。

### 3.3 能力声明：一个数据文件，两边读（本次重构的关键设计）

```jsonc
// web/src/gateway-access.json
{
  "tabs": [
    { "key": "dashboard", "label": "总览",       "cap": "pool:read",   "route": "#/" },
    { "key": "sources",   "label": "抓取源",     "cap": "sources:read","route": "#/sources" },
    // ...
    { "key": "users",     "label": "用户",       "cap": "users:read",  "route": "#/users" }
  ],
  "actions": [
    { "id": "source-form",   "cap": "sources:edit", "kind": "form" },
    { "id": "model-form",    "cap": "pool:edit",    "kind": "form" },
    { "id": "policy-form",   "cap": "policy:edit",  "kind": "form" },
    { "id": "user-form",     "cap": "users:manage", "kind": "form" },
    { "id": "key-form",      "cap": null,           "kind": "form",
      "why": "矩阵给两个角色都能建自己的密钥" },
    { "id": "model-probe-all","cap": "pool:edit",   "kind": "button" }
  ]
}
```

**为什么是数据文件而不是组件里判断**：T14 的不变量是"**每个入口都声明了能力，
且声明的名字服务端真的存在**"。如果能力名散落在各组件的 `v-if` 里，这条不变量
**无法被任何低成本测试检查**——只能靠人读代码。做成数据文件后：

- Vue 运行时遍历它渲染导航与控件；
- Go 测试读它，断言每个 `cap` 值都在 `internal/admin` 的能力词表里、
  且 admin/user 两个角色**确实有差异**（与现有
  `TestEveryCapabilityNamedInTheConsoleExists` / `TestEveryNavTabIsReachableAndRolesDiffer` 同构）。

**代价**：这个文件成了必须维护的约定。文档里写死它的地位，并在 AGENTS.md 加一条约定。

### 3.4 设计系统：浅色（Q2）

不做深色主题、不做主题切换。目标是"简洁清新"：**白底、柔和描边、克制的强调色、
大量留白、清晰的字阶**。

- 间距阶梯：4 / 8 / 12 / 16 / 24 / 32 px（只用这几档）
- 字阶：12（辅助）/ 13（表格正文）/ 14（正文）/ 16（区块标题）/ 20（页面标题）
- 颜色：中性灰阶 + **一个**强调色（状态色另取：成功/警告/危险/信息）
- 圆角与阴影：**一档**，克制
- 表格：斑马纹去掉，用**更轻的分隔线** + 行悬停
- 现状的 `✅ / ⛔ / 📌` emoji 图标换成文字徽标（emoji 在浅色下对比度不可控）

**明确不做**：暗色模式、组件库（Element Plus / Naive UI 等）、CSS 框架引入。
零第三方依赖的视觉部分靠一份手写 `tokens.css` + 少量基础组件。

### 3.5 页面与组件

| 页面 | 能力门 | 备注 |
|---|---|---|
| 登录 / 强制改密 | — | 三态互斥（登录中 / 改密中 / 应用中），由 `session.must_change_password` 决定 |
| 总览 | `pool:read` | 池状态卡片、源健康、今日探测配额 |
| 抓取源 | `sources:read` / 写 `sources:edit` | 列表 + 新增/编辑表单 + 测试/抓取/启停/删除 |
| 模型池 | `pool:read` / 写 `pool:edit` | 筛选（状态/源/仅免费）、手工添加、导入、立即探测全池 |
| API Keys | `keys:own` | admin 额外显归属列；一次性 secret 卡片 |
| 路由策略 | `pool:read` / 写 `policy:edit` | 表单 + GET→PUT 往返（见 §3.6） |
| 任务 | `tasks:read` / 触发 `tasks:run` | 作业列表 + 运行历史 |
| 请求追溯 | `requests:own` | 决策列表 + 按 id 查询 |
| 用户 | `users:read` / 管 `users:manage` | 列表、建号、升/降级、停用、重置口令、删除 |

### 3.6 已知要小心的一处

策略页是 **GET → PUT 往返**：表单读什么就原样写回什么。这在 `29a1da5` 修过一次
（`effectiveWeights` 上报失效值而非存储的零）。Vue 表单若用 `v-model` 双向绑定，
**用户没碰过的字段也会被写回**——所以策略表单的提交必须**只发送用户实际修改过的字段**，
或者整体沿用"读到什么写回什么"但确保读到的值是生效值（现在 GET 已经保证了）。
这一点写进 T26 的验收。

---

## 4. 拟新增需求条目（FR-15，草案）

| 编号 | 需求 | 优先级 |
|---|---|---|
| **FR-15.1** | **独立 web 项目**：`web/` 独立编译（Vite + Vue 3），产物 `dist/` 通过 `go:embed` 进入二进制；`go.mod` 不引入任何第三方依赖；目标机仍无需 node | P0 |
| **FR-15.2** | **能力门由数据文件驱动**：`web/src/gateway-access.json` 是 tab / 动作 → 能力的唯一声明处；Vue 运行时与 Go 测试读同一份；**沿用并改造 T14 的 8 条不变量**（1 条随 SPA 消亡，见 §1.2） | P0 |
| **FR-15.3** | **设计系统**：浅色主题、手写 CSS 变量、无组件库；8 个页面全部重做；**功能不得因重构丢失**（现有 8 个 tab、全部表单、全部动作逐项对应） | P0 |
| **FR-15.4** | **构建可重复**：`make build` 在 dist 缺失时也能成功（dist 提交进 git）；`make web` 需要 node；`go build`/`go test ./...` 在只装了 Go 的机器上可用 | P0 |
| **FR-15.5** | **会话三态**：未登录 / 必须改密（只剩改密卡）/ 正常；未登录不得看到任何业务界面；必须改密时只剩改密卡；能力清单来自 `/admin/api/session`，前端**不出现角色分支** | P0 |
| **FR-15.6** | **错误与一次性凭证**：服务端错误信封统一呈现；生成的密钥 / 初始口令**只显示一次**并可复制，且明确说明"之后无法再看" | P0 |
| **FR-15.7** | **可访问性与基本质量**：键盘可达、焦点可见、表格可横向滚动、窄屏不塌；控制台**不引入任何运行时性能问题**（100KB 量级，轮询仍 5s） | P1 |
| **FR-15.8** | **后端不因重构而变**：本次**不新增、不删除、不改语义**任何 `/admin/api/*` 端点；`web.go` 除 embed 源外零改动 | P0（约束，非目标） |

---

## 5. 已确认决策（2026-09-29，运维方确认）

| # | 问题 | 采纳的答案 | 影响 |
|---|---|---|---|
| Q1 | Vue 产物怎么进线上 | **`go:embed` 编进二进制** | FR-15.1。保持单二进制、单文件部署、远端零工具链；代价见 §2.2 |
| Q2 | 视觉基调 | **浅色为主**，不做深色切换 | FR-15.3 |
| Q3 | 前端路由 | **hash 路由** | 服务端零改动（§2.4） |
| Q4 | T14 不变量怎么办 | **保留并改造：能力声明抽成 data 文件** | FR-15.2 |

由 Q1 派生的范围决定：**Go 侧仍然零第三方依赖**，但**构建期需要 node**——
`AGENTS.md` 的"零第三方依赖"条款需要一条例外说明（§6 D18）。

---

## 6. 决策记录（已定）

| 编号 | 议题 | 决策 | 理由 |
|---|---|---|---|
| **D14** | 前端框架 | **Vue 3（`<script setup>`）+ Vue Router 4（hash）+ Vite 6**，版本在 `package.json` 锁死 | 需求方指定 Vue。选 Vite 是因为它是 Vue 生态的事实标准且产物最小；`<script setup>` 不需要单独的 SFC 编译插件配置。**不选 Nuxt/其他元框架**：控制台是纯客户端 SPA，元框架的服务端能力用不上 |
| **D15** | 产物分发 | **`web/dist/` 用 `go:embed` 编进二进制**（Q1） | 保持"单静态二进制 + 目标机零工具链"这两条现有性质，而这两条是这个项目部署形态的基础（远端实测无 node/npm，install.sh 只装预编译产物）。代价是构建期需要 node，与 D18 一并接受 |
| **D16** | 能力门机制 | **抽成 `web/src/gateway-access.json`，Vue 与 Go 测试读同一份**（Q4） | T14 花了整个任务把权限矩阵接进前端，并配了 8 条不变量。SPA 化会让静态 `data-cap` 消失，但**不变量本身比实现机制重要**：它保证"控制台显示的东西"与"服务端允许的东西"不会分家。散落在组件 `v-if` 里则该不变量无法被低成本检查 |
| **D17** | `dist/` 是否进 git | **进**（`node_modules` 不进） | §2.2：`go build` 在 embed 目录缺失时**硬失败**。提交 dist 使"只装了 Go 的机器"仍能 `go build ./...` 与 `go test ./...`，这对贡献者和 CI 都重要。代价是仓库多约 100 KB、且每次前端改动会产生一次带 hash 文件名的提交；**换来的是构建不依赖 node 环境**，这个交换划算 |
| **D18** | `AGENTS.md` 零依赖条款 | **加一条构建期例外**：Go 侧零依赖不变；构建 `web/dist` 需要 Node。**在 `web/` 内可用第三方依赖** | 原条款约束的是 Go 二进制的依赖，这一条没有变。变的是"构建这个项目需要什么"，如实写清楚比假装没有例外要好 |
| **D19** | 前端测试 | **本次不引入 vitest / 组件测试**（Q4 的推论） | 与 Q4 一致：验收靠能力数据文件的 Go 测试 + 人工浏览器验证。省掉第二套测试运行器（Node 与 Go 两边都要跑）。**代价明说：组件渲染与交互没有自动化回归保护**，所以 §8 把"逐页人工验收"写进每个 UI 任务的验收证据。<br>**缓解手段（2026-09-29 补充）**：本机已接入 `chrome-devtools` MCP（CDP），`take_snapshot`（a11y 树）+ `take_screenshot` + `list_console_messages` + `list_network_requests` 四件套能覆盖"渲染没坏 + 无报错 + 请求都成功"。它**仍是手工驱动、不是断言式回归**，但比只有 HTTP 冒烟强得多；机制见全局 `AGENTS.md` |
| **D20** | 视觉实现 | **手写 CSS 变量 + 少量基础组件，不引入组件库** | 组件库（Element Plus 等）会带入几十万字节与一套自己的设计语言，与"简洁清新"的目标相冲突，而且会把 `tokens.css` 的作用稀释掉。8 个页面用不到组件库的九成组件 |

---

## 7. 附：本次调研的证据出处

| 结论 | 证据 |
|---|---|
| 控制台 1094 行、无构建步骤 | `wc -l internal/web/assets/*`；`internal/web/web.go:3` 的包注释 |
| 28 处 `data-cap` | `grep -c 'data-cap' internal/web/assets/index.html` |
| 8 条前端不变量 | `internal/web/web_test.go`（8 个 `Test*`）+ `internal/admin/session_info_test.go`（2 个读 `../web/assets/index.html`） |
| 轮询 5s | `internal/web/assets/app.js:145` |
| embed 目录缺失时构建失败 | 本地实测 `go build`：`pattern assets/*: no matching files found` |
| embed 支持嵌套目录 | 本地实测 `//go:embed sub` + `fs.WalkDir` |
| Vite 产物可被现有 handler 服务 | 本地实测 `//go:embed dist` + `StripPrefix` + `http.FileServer`：`/admin/` 200 text/html、`/admin/assets/index-<hash>.js` 200 text/javascript |
| 未知路径返回 404 而非 index.html | 本地实测 `Handler("/admin")` 命中 `/admin/keys` |
| npm 可用、Vue 版本 | `npm view vue version` → 3.5.43；registry `registry.npmmirror.com` |
| install 时长 / node_modules / 产物体积 / 构建时长 | 本地真实 `npm install` + `vite build` 实测（§2.1） |
| 产物零外部引用 | 实测 `grep -c 'cdn\|unpkg\|jsdelivr\|googleapis' dist/**` → 0 |
| 远端无 node/npm | `ssh admin@112.126.66.21 'command -v node npm'` → 无 |
| 当前二进制 12.4 MB | `ls -la bin/gateway` |

---

## 8. 实现任务拆分（M9 控制台重构）

**排序原则**：**先打通构建链路并上线一个"最小但可用"的 Vue 控制台**（T19），
把 embed / 部署 / 测试三个风险在最早暴露；之后每批做 2~3 个页面并部署验证。
**任何一批失败都不影响运维方继续使用当前部署**（现有控制台的 API 端点全部不动，
FR-15.8），且 `web/dist` 可以随时回退到上一版提交。

| 任务 | 内容 | 触及 | 验收证据 | 依赖 | 大小 |
|---|---|---|---|---|---|
| **T19** | web 项目骨架 + 构建流水线：`web/` 独立工程、vite/vue/router 打通、`make web`、**`go:embed` 切到 `dist`**、`.gitignore` / `AGENTS.md` 更新（D18） | 新增 `web/`；`internal/web/web.go`；`Makefile` | **已达成**：Vue 3.5.43 + Vite 6.4.3 + vue-router 4.5.1，`npm install` 8s / `vite build` 0.5s / `dist` **120 KB（gzip 38.5 KB）**；`go:embed all:dist`（`all:` 是必须的，见实现说明）；**浏览器实测**（chrome-devtools MCP，隔离上下文）：登录 → 横幅显示"以 admin token 登录（无账户身份）"→ **8 个 tab 全渲染** → 点 tab 变 `/#/models`（hash 路由，服务端零改动）→ 登出回登录卡；`make build` 在 dist 最新时**跳过 Vite**（1.3s）、`touch web/src/App.vue` 后**必定重建**；旧 `assets/` 已删，全量测试通过 | — | **L** |
| **T20** | 设计系统：令牌（颜色/间距/字阶/圆角）+ 基础组件（Button / Input / Select / Table / Card / Badge / Toast / Dialog） | 新增 `web/src/tokens.js` 与 `web/src/components/` | **已达成**：令牌只有一份（`tokens.js`，组件不写具体数值）；8 个基础组件 + ToastHost + 组件总览页 `#/gallery`（不进导航但**在 `gateway-access.json` 的 pages 里声明**）；浏览器实测（chrome-devtools MCP）：登录/登出/身份正常、8 tab 渲染、**375px 窄屏不塌**（nav 换行、form-grid 降到 2 列）、**对话框 `role=dialog aria-modal` 且打开时焦点移入**、焦点环用 `:focus-visible` 只在键盘导航时出现；**看渲染结果逮到并修掉两个真 bug**（见实现说明） | T19 | **M** |
| **T21** | 会话层与能力门：`api.js` 唯一 fetch 封装、`session.js`、`gateway-access.json`、三态切换、**消费者与路由守卫** | `web/src/session.js`、`router-guard.js`、`components/AccessGate.vue` | **已达成**（`api.js`/`session.js`/三态在 T19 已建，因为能力不变量不许有窗口期；T21 补上真正缺的四件）：**① 路由守卫**——导航按能力过滤了但地址栏没有，`user` 手输 `#/users` 原本会渲染出那个页面（服务端随后逐个请求 403，页面看着加载了内容全是错）；现在被弹回第一个可见 tab，admin 输同一个 URL 仍留在用户页。**② 轮询**——会话只在启动取一次，管理员降级/停用后界面不变；现 30s 重读 `/session`，离开就绪态即停。**③ `AccessGate`**——`allows()` 此前**没有任何消费者**，6 个页面即将依赖一个从未被证明可用的机制。**④ 403 `password_change_required`** 接到界面上。浏览器实测（两个隔离上下文、两个角色）：admin 8 tab / 15 能力，user 7 tab / 6 能力 | T20 | **M** |
| **T22** | 导航外壳 + 总览页 | `web/src/pages/`、`web/src/components/` | 8 个 tab 按能力渲染；**`user` 登录时看不到"用户"页**（截图证据）；池状态卡片、源健康表、今日探测配额 | T20、T21 | **M** |
| **T23** | 只读页：抓取源（列表）、模型池（筛选）、任务（作业+历史）、请求追溯（决策+按 id 查） | `web/src/pages/` | 4 页功能与现状**逐项对应**，无功能丢失；轮询仍 5s 且**切页不重建定时器**；筛选条件与后端 query 参数一一对应 | T22 | **L** |
| **T24** | 密钥页 | `web/src/pages/` | admin 显归属列、`user` 见说明文案；**归属过滤仍由服务端做**（`src/` 内无 `owner_id` 过滤，`grep` 断言）；一次性 secret 卡片可复制并说明"只此一次"；撤销与删除**是两个按钮**（现状已是两个，不合并） | T22 | **M** |
| **T25** | 用户管理页 | `web/src/pages/` | 列表（角色/状态/最近登录/密钥数/当日用量，**带日期**）；建号（留空则生成口令，只显示一次）；升/降级、停用/启用、重置口令、删除；**最后一个 admin 的三条操作显示服务端给的冲突信息**（409 `last_admin`）；**`user` 角色整页不渲染** | T22 | **M** |
| **T26** | 写操作页：源管理表单、模型池手工添加/导入、策略表单 | `web/src/pages/` | 三个表单逐字段对应现状；**策略页只提交用户实际改过的字段**（§3.6）；导入 JSON 校验失败给出可读信息；破坏性操作（删源、删模型、导入覆盖）有确认 | T22 | **L** |
| **T27** | 测试迁移：8 条不变量改读 `web/src/gateway-access.json`；`internal/web/web_test.go` 重写指向 `web/dist`；`AGENTS.md` 加"能力声明只在数据文件里"约定 | `internal/web/web_test.go`、`internal/admin/session_info_test.go`、`AGENTS.md` | §1.2 表中 7 条**逐条**有对应测试且通过；**能力名交叉检查仍然有效**（故意写错一个能力名，测试必须失败）；"消亡"的那条在文档里记明，**不用别的测试假装覆盖** | T21 | **M** |
| **T28** | 部署与线上验证 | `deploy/`、bundle 流程 | 部署到 `admin@112.126.66.21`；`verify.sh` 全绿（**含新增的控制台可达性与资源 Content-Type 检查**）；**两个角色各自的界面截图**（`chrome-devtools` MCP 落盘，不进上下文）；**每个页面一条"控制台无报错 + 网络请求无失败"**的检查记录；`/v1/models` 数据面不受影响；回退演练：换回上一版 `web/dist` 提交即可恢复 | T23~T27 | **M** |

#### T19 实现说明：三个"静默失败"是这一批真正的主题

**1. `//go:embed dist` 会静默跳过点开头的条目。** 实测：`//go:embed dist` 产出
`[dist/assets/a.js dist/index.html]`，而 `//go:embed all:dist` 才有
`[dist/.vite/manifest.json dist/assets/a.js dist/index.html]`。Vite 把 manifest 放在
`dist/.vite/`，所以**写成普通 `dist` 的话构建是绿的、二进制里就是没有那个文件**。
现在用的是 `all:dist`，并有测试比对"磁盘上的 dist"与"嵌入的集合"——陈旧构建和
漏嵌入两种情况都会被抓到。

**2. `go:embed` 够不到包目录外的文件，所以产物必须落在 `internal/web/dist`。**
另一种做法是在构建后把 `web/dist` 复制过去，而那是**一个静默的陈旧产物陷阱**：
忘了复制时二进制嵌的是上一版，构建**不报错**、测试也全绿。让 Vite 直接输出到 embed
源头上，这个失败模式就不存在了。代价是构建产物落在 Go 源码树里，用注释和 AGENTS.md
第 16 条讲清楚。

**3. 能力交叉检查不能有窗口期。** 原来两个交叉检查读 `index.html` 的 `data-cap`，
SPA 化后那些属性不存在了——最省事的是删掉，T27 再加回来。但那是**三个任务的无保护
窗口**，而 §8.3 把"能力门散落回组件"列为高概率失效。所以 T19 就建出
`gateway-access.json` 并把测试**指着它**（而不是删），并补了一条
`TestUngatedActionsAreJustified`：无闸动作必须写明理由，且只允许那四个合法例外
（登录 / 改密 / 建自己的密钥 / 只读查询）。

**T19 移除了 7 条前端不变量**（读静态标记的那些：tab 声明能力、表单被闸或写明理由、
禁止按角色分支、归属过滤不在前端做、靠 /session 学强制改密、脚本引用的 id 存在、
`render()` 派发有对应函数），它们在 `web_test.go` 的文件头注释里**逐条列明**迁往 T27
的哪一处。**其中"脚本引用的 id 存在"这一条随 SPA 消亡且无对应物**，没有用别的测试
假装覆盖。剩下 6 条由 T27 读 `web/src/**` 恢复。

**顺带做对的一件小事**：带内容哈希的资源给 `max-age=31536000, immutable`，而
`index.html` 是 `no-store`。前者安全（文件名带哈希，改了就是新 URL），后者必须如此——
它是指向当前哈希资源的那一环，缓存它正是"部署后浏览器还加载旧 bundle"的成因。
只有文件名里确实带哈希的资源才配长缓存，`isHashedAsset` 就是为此。

**实测发现，记给 T28**：应用启动时 `loadSession()` 会探一次 `/session`，未登录时得到
**401**，浏览器会把它记成一条 console error。行为是对的（随后回落到登录卡），但
**T28 的"控制台无报错"判据必须把这条 401 计入白名单**，否则每次验收都会假失败。

**构建流水线**：`make build` 依赖 `$(BIN)/.console-stamp`，后者只在
`web/src`、`web/index.html`、`web/package.json` 里存在比 `internal/web/dist/index.html`
更新的文件时才跑 Vite。两个方向都实测过：dist 最新 → 1.3s 跳过；`touch` 一个组件 →
必定重建。`make force-web` 无条件重建。`make test` 同样依赖它，因为 dist 缺失时
`go test` 会在 embed 处失败。`internal/web/dist` **提交进 git**（D17），
`web/node_modules` 不提交。

#### T19 实现说明：三个"静默失败"是这一批真正的主题#### T21 实现说明：T19 抢跑了一部分，但真正的洞在"地址栏"和"没有消费者"

**先说清边界**：`api.js`（唯一 fetch 封装）、`session.js`（会话状态 + `can` /
`visibleTabs` / `allows`）、`gateway-access.json`、三态切换，在 T19 就已经建好了——
因为文档 §8.3 把"能力门散落回组件"列为高概率失效，我就没让能力不变量有三个任务的
无保护窗口。**T19 抢跑的这部分不算 T21 的功劳**，T21 做的是它没做的四件事。

**1. 洞在地址栏，不在导航。** 导航按能力过滤了，但**路由表没有**。一个普通账户在地址栏
直接输 `#/users`，控制台会照常渲染出用户管理页，然后服务端对每个请求回 403——于是页面
看着加载了、内容全是错。服务端拦住是底线（那才是真正的强制），但界面上出现一个"存在却
不能用"的页面，是在告诉运维"这个功能坏了"。所以加了路由守卫：目标是调用者没有的标签页
就把他送回第一个他有的。这**不是安全措施，是让界面与权限一致**，注释里写明了这一点，
免得后人以为可以靠它当防线。

守卫有两个必须处理的边界，都是写的时候撞出来的：
- **首次导航时会话还在加载**。不处理的话会把"还不知道能不能看"的路由判成不可见，
  把所有人（包括管理员）踢到总览页。所以守卫在 `state === 'unknown'` 时 await 首次加载。
- **待改密状态不路由**。此时整屏只有改密卡，导航到哪一页都没有意义。

**2. 轮询间隔 30s 而不是沿用旧控制台的 5s。** 两者回答的问题不同：5s 那次轮询的是
**页面数据**（运维盯着的东西），而 `/session` 回答的是"我还是谁、还能做什么"。
**真正的强制在服务端每一次请求上**——账户被停用时下一次 API 调用就 401，不需要控制台
知道。所以这里要解决的只是"角色变了界面要跟着变"，那是显示问题，30s 够，而 5s 会让每个
打开的控制台每分钟多打 11 个请求。轮询只在就绪态进行：未登录时重复打 `/session` 只会
多出一串 401，而那正是浏览器控制台里唯一那条"报错"，白占 T28 的验收注意力。

**3. `allows()` 此前一个消费者都没有。** T23~T26 要让 6 个页面依赖它，而它从未被证明
可用——这是"写完组件和测试就想跳过看效果"的另一种形态：接口对了，但从没有人真的问过
"它准不准"。所以加了 `AccessGate` 组件，并在组件总览页放了一个**真实演示**：
一个 `users:manage` 门后的按钮（admin 可见、user 不可见）、一个 `key-form` 门后的按钮
（两个角色都可见，因为矩阵明文给了这个能力）、以及一个带 fallback 文案的门。
然后**用两个隔离上下文、两个角色分别登录去验**——这既是 T21 的验收，也提前做了 T28
要的"两个角色各自的界面"。

**4. 403 `password_change_required` 之前没人处理。** `/session` 本身在允许清单里，所以
正常路径靠它的 `must_change_password` 字段就知道该显示改密页。但**其它端点不在清单里**：
一个待改密账户如果浏览器里还留着上一次的标签，那些请求会得到这个 403，界面必须塌缩成
改密卡，而不是把服务端的拒绝原样显示成一个看不懂的提示。

**验证方式**：这次没有只做单测。T21 的核心性质（两个角色看到不同的界面、隐藏页进不去）
**在任何 Go 测试里都测不到**——它是浏览器里的事。所以开了两个 `isolatedContext`、
分别用 token 与账号口令登录，断言的是 DOM 与最终 URL：

| 断言 | admin | user |
|---|---|---|
| 导航项 | 8 项 | 7 项（无"用户"） |
| 顶栏身份 | 以 admin token 登录（无账户身份） | dana（user） |
| 手输 `#/users` | 停在 `#/users` | **弹回 `#/`** |
| `users:manage` 门后的按钮 | 可见 | **不可见** |
| `key-form` 门后的按钮 | 可见 | 可见 |
| 带 fallback 的门 | 隐藏 fallback | **显示 fallback 文案** |

**顺带记一条**：这轮里 `fill` 工具对 `BaseInput` 不生效（值没进 Vue 状态），而真实
键入正常。第一反应是"改完表单坏了"，实际上真实用户是键入或粘贴，两者都触发 `input`。
记在这里是因为下次还会遇到，而它**不是**产品缺陷。

#### T21 实现说明：T19 抢跑了一部分，但真正的洞在"地址栏"和"没有消费者"#### T20 实现说明：这一批的价值全在"看渲染结果"，而不是写组件

写这套组件的过程中我一度想跳过看实际渲染——组件都写对了、测试也过了。**正是截图
暴露了两个真 bug，而这两个都不会被任何测试发现：**

**1. `scoped` 样式到不了 `v-html` 的内容。** `BaseBadge` 原本是 scoped 样式，组件里用
正常，但在**表格单元格里徽标是 `v-html` 注入的**，于是表格里的状态徽标**完全没有
样式**——而"状态徽标"恰恰是表格里最需要它的东西。看得见的现象是：一列纯文本的
available / degraded / quarantined。

我第一反应是在总览页里手写一份 `.badge` 副本，并在注释里承认这是"真实的重复，
正解是把样式提成全局的"。**那个注释就是在说"这里有个问题我知道但先不修"**，所以
直接改成：徽标样式放进 `tokens.js` 的全局块，`BaseBadge` 不再有 style。状态徽标需要
同时以组件和 HTML 片段两种形态存在，它的样式就必须是全局的——这不是妥协，是它同时
服务两种渲染方式的事实。

**2. `align-items: flex-end` 遇到高度不一的字段，基线就错开。** 输入框那行里"文本"
没有 hint、"口令"有 hint、"错误态"有 error，三者高度不同，flex 底对齐后标签与输入框
互相错位，看着像坏了。正解不是"再调一个 margin"，而是**表单用 grid**
（`form-grid`，`repeat(auto-fit, minmax(200px, 1fr))`）：每一行自己排版，高矮不影响
别人。这个类进了 `tokens.js`，T23/T26 的所有表单都直接受益。

**修第 1 个之后我又犯了一次同类错误**：把 `row--wrap` 一律换成 `form-grid`，
结果徽标区和按钮区的小物件被 grid 单元格拉成了整条宽条。**表单字段该用 grid，
"一串小物件"该用可换行的 row**——这两者的区别就是单元格里那个东西是不是一个字段。
这条区别也写进了 `tokens.js` 的注释里。

**顺带记一条给 T23+ 的坑**：浏览器里 `navigate_page` 到**只有 hash 不同**的 URL
**不会重新加载**，所以改完前端看不到变化时，先确认是不是根本没刷新（我为此白查了一
轮"为什么徽标还是宽的"）。`reload` 加 `ignoreCache: true` 才可靠。

**关于组件总览页**（`#/gallery`）：它存在的理由是 **T20 的验收本身就是"看得对不对"**，
而如果设计系统只能等所有页面做完才有东西可看，那 T20~T26 之间改一个间距就没有对照物。
它是**静态**的（不调 API、不读状态），但仍然在 `gateway-access.json` 的 `pages` 里
声明，并要求写明理由——"它不碰数据所以不用管"正是那种一开始说得通、后来被人照抄的
例外。为此给交叉检查加了 `pages` 的覆盖（无能力时必须有 `why`）。

**没做的两件事，都是有意的**：焦点陷阱（Tab 不跑出对话框）没做——只有破坏性操作用
对话框，代码量不值；表格排序没做——排序是交互决策不是基础组件能力，交给 T23 的
模型池页按需要定。

**两处按实际使用反馈补的修正**（都不是"看截图能一眼看出来"的类型，所以值得记下来）：

1. **登录 / 改密页居中。** 原来登录卡套用应用的外层容器（左对齐、顶对齐），于是整屏
   只有一张卡却贴在左上角——**看起来像内容没加载出来**，这是它真正的危害。改成
   `shell--auth` 居中布局。修的时候撞到一个细节：`BaseCard` 带
   `margin-bottom: var(--sp-4)`，而 **margin 不参与 flex 居中的计算**，所以盒子带着
   16px 下边距会比几何中心低 8px。肉眼能看出来，但如果只看"居中了没有"就会放过——
   这正是"看渲染结果"要反复做而不是做一次的原因。登录态单独取消这张卡的下边距。
2. **居中偏上（光学居中）**，按运维方的观感要求调整。做法是给容器加
   `padding-bottom: 14vh`：`justify-content: center` 把内容放在**内容框**的中心，
   而内容框被下内边距抬高了一截。14vh 是试出来的，再多就明显偏上、失去"居中"的意思。
   375px 窄屏下同样协调（14vh ≈ 100px），已实测。

**顺带做的一件事**：`npm run dev` 单独跑会满屏
`http proxy error: /admin/api/session / ECONNREFUSED 127.0.0.1:8787`——它只起前端，
而控制台**没有任何自己的数据**，没有后端就没有可开发的东西，而那条报错长得像前端 bug。
加了 `make web-dev`（`scripts/web-dev.sh`）一并拉起网关与 Vite：共用一个**临时 state
目录**（碰不到真实状态）、把周期任务推到很远（不会自己去 discover 或探测）、并**把
开发用 token 打印出来**（要靠翻日志才能开始工作的人，是不会开始工作的人）。前端开发
**不消耗任何上游推理额度**——控制台只读写管理 API。

#### T20 实现说明：这一批的价值全在"看渲染结果"，而不是写组件### 8.1 明确不在本次范围内

| 项 | 原因 |
|---|---|
| 后端任何改动（端点、语义、权限） | FR-15.8：重构的是前端，后端不动 |
| 暗色主题 / 主题切换 | Q2 |
| 组件库、CSS 框架 | D20 |
| vitest / 组件测试 | D19；代价是组件渲染无自动化回归，靠 T28 的人工验收 + `chrome-devtools` MCP 的四项检查部分弥补 |
| 移动端专门布局 | 目标是运维在桌面浏览器上使用；只要求"窄屏不塌"（T20） |
| i18n / 多语言 | 现状是中文界面，本次不引入 |
| 图表库（趋势图等） | 总览现状是数字卡片；加图表属于新功能，不是重构 |

### 8.2 建议的执行顺序

```
T19（构建链路 + 最小控制台上线）        ← 先把 embed / 部署 / 测试三个风险暴露掉
  T20（设计系统）→ T21（会话与能力门）
       T22（外壳 + 总览）→ T23（只读页）
                          ├─ T24（密钥页）
                          └─ T25（用户页）
       T26（写操作页）
  T27（测试迁移）
  T28（部署与线上验证）
```

**T19 单独一批上线**是刻意的：它换掉了 embed 源、动了 Makefile、删掉了旧资产，
这三件事里任何一件出错都会让控制台空白，而此时后端 API 一个字没改，
运维随时可以把 `web/dist` 换回上一版提交恢复。

### 8.3 风险与缓解

| 风险 | 概率 | 影响 | 缓解 |
|---|---|---|---|
| `go build` 因 dist 缺失而失败，CI/新人卡住 | 高（不缓解必然发生） | 阻塞 | D17：`dist/` 提交进 git；`make build` 串上 `make web` |
| 能力门散落回组件 `v-if`，T14 不变量失效 | **高**（重构时最容易犯） | 权限显示与实际不符 | D16 数据文件 + T27 的交叉检查**故意写错能力名时必须失败** |
| 功能在搬迁中丢失 | 中 | 回归 | T23/T26 的验收是"逐项对应现状"，不是"看起来差不多" |
| 策略页 GET→PUT 把用户没碰的字段写回 | 中（现状已有同类问题，`29a1da5`） | 配置被意外改动 | §3.6 + T26 只提交改动字段 |
| `web_test.go` 依赖构建产物路径导致 CI 莫名失败 | 中 | 阻塞 | T27 独立处理，并改读 `web/src/` 而非 `dist` |
| 前端无自动化回归保护 | **确定**（D19 的代价） | 回归靠人工发现 | T28 逐页人工验收 + 截图入提交信息；**已用 `chrome-devtools` MCP 部分缓解**（可取 a11y 树、查控制台报错与失败请求，比纯截图更容易定位"渲染坏了但看不出"）；仍是手工驱动，不是断言式回归 |
| 894 MB 单机上加载 SPA 更慢 | 低 | 体验 | 实测产物 100 KB / gzip 35 KB，且**同源静态文件由 nginx 直接缓存**；T28 顺带量一次首屏时间 |

---

## 9. 收尾时要一并更新的文档

| 文档 | 改什么 |
|---|---|
| `AGENTS.md` | 目录结构加 `web/`；技术栈表加"构建期需要 Node"；开发约定加两条：能力声明只在 `web/src/gateway-access.json`；**前端改动必须过 `make web` 再 `make build`** |
| `README.md` | "零第三方依赖"改为"Go 侧零第三方依赖；构建控制台需要 Node"；快速开始加 `make web` |
| `docs/DEPLOY.md` | 加一节：控制台是编译进二进制的产物，升级控制台 = 升级二进制 |
| `docs/requirements.md` | FR-15 落地后，把 §1.2 表中 7 条保留的不变量与 1 条消亡的，正式写进需求 |

> **不属于本仓库的**：浏览器/CDP 的机器级配置写在**全局** `~/.config/opencode/AGENTS.md`
> （WSL2 环境、端点、参数名来源与隐私开关的理由）。本仓库 `AGENTS.md` 只留一条"UI 改动后
> 要过浏览器验证"的约定，不复制端点与 IP——那些是环境事实，会随机器变，且不该进版本库。
