# llm-api-gateway

从各 LLM 中转站自动抓取**免费模型**，实测可用性后放入模型池，并对外提供
**OpenAI 兼容 + Anthropic 兼容** 的统一入口，默认路由到**最新的可用免费模型** ——
避免手动切换模型。

- 语言/运行时：**Go 1.27**，单进程、单二进制、零第三方依赖
- 上游：OpenRouter（内置适配器）及其他 OpenAI/Anthropic 兼容中转站
- 状态：**M0 技术验证已通过**（见 `docs/tech-spike.md`），当前进入 M1

## 文档

| 文档 | 内容 |
|---|---|
| [`docs/requirements.md`](docs/requirements.md) | 需求文档：背景/目标、FR-1~FR-12、NFR、数据模型、接口契约、技术选型、里程碑、风险、验收标准、开放问题 |
| [`docs/tech-spike.md`](docs/tech-spike.md) | M0 技术验证报告：四项门槛结果、真实上游记录、关键发现（F1~F6）与 M1 行动项 |

## 快速开始

```bash
# 1. 一次性抓取真实目录，看有多少免费模型（公开端点，不需要 key）
go run ./cmd/gateway -discover -top 10

# 2. 查看上游配额（不消耗推理额度）
export OPENROUTER_API_KEY=sk-or-v1-...
go run ./cmd/gateway -check-key

# 3. 本地端到端演示：抓取 → 免费判定 → 池 → 路由 → 流式 → 故障转移
./scripts/m0-demo.sh

# 4. 起服务（默认监听 127.0.0.1:8787）
go run ./cmd/gateway -only-free -discover-on-start
```

客户端调用（OpenAI 格式，流式）：

```bash
curl -N -H 'Content-Type: application/json' \
  -d '{"model":"auto","stream":true,"messages":[{"role":"user","content":"hello"}]}' \
  http://127.0.0.1:8787/v1/chat/completions
```

响应头会告诉你实际用了哪个模型、来自哪个源、尝试了几次：

```
X-Gateway-Model: nex-agi/nex-n2.5-mini:free
X-Gateway-Source: src
X-Gateway-Attempts: 2
```

## 目录结构

```
cmd/gateway/          服务进程：发现、池、路由、OpenAI 兼容入口、周期任务
cmd/mockupstream/     OpenAI 兼容 mock 中转站（零上游消耗地演练流式与故障转移）
internal/catalog/     目录抓取、免费判定规则 R1–R5、上游配额查询
internal/pool/        模型池：条目、状态机、newest-free-first 排序与过滤
internal/gateway/     OpenAI 入口、模型改写、流式透传、首字节前重试、状态回写
internal/sched/       周期任务：互斥、手动触发、运行历史
internal/sse/         SSE 编解码（为 Anthropic 协议翻译预留）
docs/                 需求文档与 M0 报告
scripts/m0-demo.sh    M0 可复现实验脚本
```

## 常用命令

```bash
make build      # 编译到 bin/
make test       # go test ./...
make race       # go test -race ./...
make vet        # go vet ./...
make fmt        # gofmt -l -w .
make demo       # 端到端演示（脚本）
make discover   # 真实目录抓取
make run        # 起服务
make clean
```

## 已实现 / 未实现（截至 M0）

**已实现**：免费模型发现与规则化判定（R1–R5，含证据留档）、模型池与状态机常量、
newest-free-first 路由与能力/上下文过滤、OpenAI `/v1/chat/completions` 与 `/v1/models`、
SSE 真流式透传（不缓冲）、首字节前故障转移与 429 状态回写、健康/就绪检查、
周期任务调度、结构化日志。

**未实现（M1+）**：可用性探测与配额预算（FR-3）、池持久化（FR-12）、
网关自身鉴权（FR-10）、Anthropic `/v1/messages`（FR-6.2/6.7）、
熔断与多 key 轮换（FR-5.4/FR-1.3）、管理 API 与 Web 控制台（FR-8/FR-9）。

> M0 的已知捷径：发现后的模型直接标记为 `available`（尚未探测）。M1 会改回
> `candidate`，只有探测通过才进入路由。

## 环境要求

Go 1.27+（`go.mod` 声明 1.27.1）。官方 tarball 安装：

```bash
curl -LO https://go.dev/dl/go1.27.1.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.27.1.linux-amd64.tar.gz
export PATH=$PATH:/usr/local/go/bin     # 建议写入 ~/.bashrc
go version                              # go version go1.27.1 linux/amd64
```

## 免责声明

免费模型的可用性、内容策略与合规性由使用者自行判断与承担；本项目不绕过任何上游
ToS 或配额限制，速率限制仅为自我保护。