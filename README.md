# llm-freepool

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![Dependencies](https://img.shields.io/badge/dependencies-0-brightgreen)](#)

从各 LLM 中转站自动发现**免费模型**，实测可用性后放入模型池，并对外提供
**OpenAI / Anthropic 兼容**的统一入口，默认路由到**最新的可用免费模型** —— 免去手动切换模型。

单进程、单二进制，Go 侧**零第三方依赖**；管理控制台（Vue）经 `go:embed` 编入二进制，
目标机无需 Go 也无需 Node。

## 特性

| 能力 | 说明 |
|---|---|
| 目录抓取与免费判定 | 多源抓取，按 R1–R6 规则判定"免费"并留证据（`free_evidence`） |
| 分级探测 | L0 元数据 / L1 端点统计（**不耗配额**）/ L2 最小对话请求；每日预算守卫 |
| 模型池与状态机 | candidate → available → degraded → quarantined，指数退避 + 连续成功恢复 |
| 多协议入口 | OpenAI Chat Completions、Anthropic Messages、OpenAI Responses，SSE 真流式 |
| 协议直通优先 | 源支持该协议就不翻译；否则自动双向翻译（含工具调用、用量、错误信封） |
| 加权打分路由 | 新近度 / 成功率 / 延迟 / 上下文余量 / 人工权重，全部可配 |
| 故障转移与熔断 | 首字节前换模型重试；模型级 + 源级熔断；网关侧网络故障不惩罚模型 |
| 持久化与运维 | 原子写 + 时间戳备份 + 损坏回退；周期任务；审计流与请求轨迹 |
| 控制台与鉴权 | Web 控制台、`gw-` 客户端 Key、管理令牌、角色与能力矩阵 |
| 部署 | 单二进制、Docker/Compose、systemd（沙箱化） |

## 快速开始

```bash
# 依赖：Go 1.27+（见 docs/DEVELOPMENT.md）
make init                       # 生成 config.json
make discover                   # 抓取免费模型（公开端点，不耗推理额度）
make probe                      # 探测可用性（受每日预算限制）
make pool                       # 查看模型池
make serve                      # 起服务，默认 127.0.0.1:8787
```

控制台在 `http://127.0.0.1:8787/admin/`（未设置 `GW_ADMIN_TOKEN` 时，首次启动会生成管理令牌并写入 `<state_dir>/admin-token`）。

抓取源（中转站）直接在控制台「抓取源」页面新增 / 编辑 / 删除，每个源只需填一把上游密钥
（D24）；密钥加密存 `<state_dir>/secrets.json`，页面只显示掩码。也可以在 `config.json`
的 `sources[]` 里预先写好，或用 CLI 注入：

```bash
freepool setkey -source <id> -value -      # -name 可选，默认取源 id
```

环境变量不再是配置方式：只在首次启动时对已存在的配置做一次兼容搬运（旧配置的 `api_key_env`
或与之同名的变量），之后不再读取。

客户端 Key（`/v1/*` 默认必须携带）生成一次即可：

```bash
freepool keys -action create -label first -allow '*:free'
```

客户端调用（OpenAI 格式，流式）：

```bash
curl -N -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer <gw-key>' \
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

## 客户端接入

`model` 填 `auto`（默认路由策略）或控制台里新建的策略名；`GET /v1/models` **只列策略名**
（`owned_by="gateway"`），不列真实模型——具体用哪个上游模型由网关每次请求时决定。
需要看原始池用 `GET /admin/api/models` 或 `freepool pool`。

```bash
# OpenAI Chat Completions
curl -N http://127.0.0.1:8787/v1/chat/completions \
  -H 'Content-Type: application/json' -H 'Authorization: Bearer <gw-key>' \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}'

# OpenAI Responses
curl -N http://127.0.0.1:8787/v1/responses \
  -H 'Content-Type: application/json' -H 'Authorization: Bearer <gw-key>' \
  -d '{"model":"auto","stream":true,"input":"hi"}'

# Anthropic Messages（x-api-key，anthropic-version 缺省 2023-06-01）
curl -N http://127.0.0.1:8787/v1/messages \
  -H 'Content-Type: application/json' -H 'x-api-key: <gw-key>' \
  -d '{"model":"auto","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

官方 SDK 均可直接使用（`base_url` 指向 `/v1`，`api_key` 用 `gw-` Key）：

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8787/v1", api_key="<gw-key>")
resp = client.responses.create(model="auto", input="用一句话介绍你自己")
print(resp.output_text, resp.usage.total_tokens)
```

## 配置

`config.json`（`freepool init` 生成，`config.example.json` 为参考）：

| 段 | 关键字段 | 说明 |
|---|---|---|
| `state_dir` | | 运行态目录，默认 `state`；可用 `GW_STATE_DIR` 覆盖 |
| `server` | `bind`, `port` | 监听地址；可用 `GW_BIND` / `GW_PORT` 覆盖 |
| `sources[]` | `id`, `name`, `type`, `base_url`, `api_key`, `enabled`, `rpm_limit`, `protocols`, `free_rules` | 每源一份；`id` 必填，一个源一把密钥（`api_key` 只是密钥名，值在加密库）；也可在控制台「抓取源」增删改 |
| `security` | `require_client_key`, `admin_token_env`, `log_payloads` | `/v1/*` 鉴权、管理令牌来源、日志策略 |
| `probe` | `enabled`, `daily_l2_limit_per_source`, `concurrency`, `timeout_ms`, `trust_l1`, `levels` | 探测策略与预算 |
| `policy` | `only_free`, `require_probe_pass`, `max_attempts`, `weights`, `penalties`, `breaker` | 路由策略与打分权重 |
| `schedule` | `discover_seconds`, `probe_seconds`, `persist_seconds` | 周期任务间隔 |

配置写错会**拒绝启动**并指出具体问题（不静默重建池）。启动前可先跑 `make check-config` 预检。

## 工作原理

抓取目录 → 免费判定（R1–R6）→ 分级探测（L0/L1/L2，预算守卫）→ 模型池状态机 →
加权打分路由 → 首字节前故障转移 → 结果回写统计与熔断器。

细节见 [`docs/DESIGN.md`](docs/DESIGN.md)：免费判定规则、探测与预算、状态机、
协议翻译矩阵、Responses API 兼容范围、路由打分公式、熔断策略。

## 支持的中转站

| 源类型 | 抓取形状 | L1（免费端点统计） | 配额自检 | 说明 |
|---|---|---|---|---|
| `openrouter` | OpenRouter 形状（含 `pricing`/`context_length`/`architecture`） | ✅ `/models/{id}/endpoints` | ✅ `GET /key` | 免费判定主要靠 R1（`:free`）与 R2（价格全零） |
| `openai_compatible` | OpenAI 形状 `GET /models` | ❌ | ❌ | 任何 OpenAI 兼容中转站，零代码接入 |
| `anthropic_compatible` | 同上 | ❌ | ❌ | 只声明 Anthropic 协议 |
| `modelscope` | OpenAI 形状但**无价格字段**，且混入非 chat 条目 | ❌ | ❌（目录公开） | 需要 `assume_all_free`（R6）；非 chat 条目自动过滤 |
| `manual` | 手工登记 | ❌ | ❌ | 管理面手动加模型 |

接入新源（含完整的 ModelScope 实测记录与代码改动清单）见 [`docs/SOURCES.md`](docs/SOURCES.md)。

## 文档

| 文档 | 内容 |
|---|---|
| [`docs/DESIGN.md`](docs/DESIGN.md) | 设计说明：免费判定、探测预算、状态机、协议翻译、路由打分、熔断 |
| [`docs/DEVELOPMENT.md`](docs/DEVELOPMENT.md) | 开发环境、构建、测试与验收、控制台开发、发布 |
| [`docs/requirements.md`](docs/requirements.md) | 需求文档（FR-1~FR-12、NFR、数据模型、验收标准、决策记录） |
| [`docs/requirements-20260929.md`](docs/requirements-20260929.md) | 管理控制台重构（Vue）调研与实现记录（FR-15、D14~D20、T19~T28） |
| [`docs/requirements-20260928.md`](docs/requirements-20260928.md) | 存储后端选型与账户模块调研（FR-13/FR-14 草案） |
| [`docs/POLICIES.md`](docs/POLICIES.md) | 路由策略（虚拟模型）设计与实现记录 |
| [`docs/SOURCES.md`](docs/SOURCES.md) | 接入新中转站指南 |
| [`docs/DEPLOY.md`](docs/DEPLOY.md) | 远程部署、运维、故障排查、加固 |
| [`docs/REAL_ENV.md`](docs/REAL_ENV.md) | 接入真实客户端（Claude Code / Cline / SDK） |
| [`docs/M5.md`](docs/M5.md) | 打包、预检、压测与验收报告 |
| [`docs/M9.md`](docs/M9.md) | 控制台重构收尾报告 |
| [`docs/tech-spike.md`](docs/tech-spike.md) | M0 技术验证报告 |

## 部署

### Docker / Compose

```bash
docker build -t llm-freepool:dev .
GW_HOST_PORT=8788 GW_ADMIN_TOKEN=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n') \
  docker compose up -d
```

镜像基于 alpine + 静态二进制，非 root 运行，`HEALTHCHECK` 打 `/healthz`，状态落在卷里
（`pool.json` / `stats.json` / `budget.json` / `keys.json` / `users.json` / `backups/`，
权限 0600）。`docker-compose.yml` 默认连本地 mock 中转站，可零配额演练；接真实上游时删掉
`mockupstream` 服务、把 `container/config.json` 换成你的源即可。

### systemd

```bash
sudo ./deploy/install.sh          # 建用户、装二进制、生成配置与随机管理令牌、启用服务
sudo systemctl status llm-freepool
```

安装后：上游密钥在控制台「抓取源」页面填写，或用 `freepool setkey`（部署脚本也提供
`deploy/setkey.sh`）；`/etc/llm-freepool/env` 只放 `GW_ADMIN_TOKEN`（D23）。配置在
`/var/lib/llm-freepool/config.json`，按需修改后 `systemctl restart llm-freepool`。
单元带沙箱（`ProtectSystem=strict`、`SystemCallFilter=@system-service`、
`StateDirectory=llm-freepool`），`SIGTERM` 时留 30s 落盘。

完整的交叉编译、验证、升级与故障排查见 [`docs/DEPLOY.md`](docs/DEPLOY.md)。

## 开发

```bash
make build        # 编译到 bin/
make test         # 单元测试
make race         # 单元测试（-race）
make demo         # 端到端演示（本地 mock，零上游配额）
make acceptance   # AT 验收套件（本地 mock，退出码=失败数）
make loadtest     # NFR-1 压测
make sdk-smoke    # 官方 SDK 冒烟（先 make serve）
```

环境要求、控制台开发（`make web-dev`）、发布流程见 [`docs/DEVELOPMENT.md`](docs/DEVELOPMENT.md)；
面向 AI 编码助手的仓库约定见 [`AGENTS.md`](AGENTS.md)。

## 贡献

Issue 与 PR 都欢迎。提交前请确保：

- `make fmt vet test` 通过；改动请求路径加跑 `make race` 与 `make loadtest`
- 新增内部包/关键路径带 `_test.go`，涉及时序与并发的断言要确定性（见 `internal/gateway/server_test.go` 的 gated mock）
- 改动控制台后过浏览器验证，并 `make web` 重建产物
- 新增管理路由要在 `internal/admin/capability_test.go` 的矩阵表里加一行

## 许可证

[MIT](LICENSE)。

## 免责声明

免费模型的可用性、内容策略与合规性由使用者自行判断与承担；本项目不绕过任何上游
ToS 或配额限制，速率上限与探测预算都是为自我约束而设。