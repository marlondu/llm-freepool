# AGENTS.md — llm-api-gateway (Go)

本工作区（`/home/adu/install/mojo`）是 **llm-api-gateway** 项目：从各 LLM 中转站
自动发现免费模型、实测可用性、放入模型池，并对外提供 OpenAI/Anthropic 兼容入口，
默认路由到最新的可用免费模型。

## 技术栈

| 项 | 值 |
|---|---|
| 语言 | **Go 1.27.1**（`go.mod` 声明 `go 1.27.1`） |
| 依赖 | **零第三方依赖**（仅标准库）——引入依赖需有明确理由 |
| 部署形态 | 单进程、单二进制（`bin/gateway`） |
| 工具链路径 | `/usr/local/go/bin`（若未安装到该处，见下方"环境"） |
| 状态 | M0 技术验证已通过，进入 M1 |

## 环境

```bash
export PATH=$PATH:/usr/local/go/bin     # 已写入 ~/.bashrc
go version                              # go version go1.27.1 linux/amd64
```

Go 1.27.1 已安装于 `/usr/local/go`（官方 tarball）。注意：`.bashrc` 只对**交互式**
shell 生效；脚本或 `bash -lc` 需自行加 PATH。

上游密钥通过环境变量提供：`OPENROUTER_API_KEY`（其余源见配置文件 `sources[].api_key_env`）。

## 目录结构

```
cmd/gateway/          服务进程：发现、池、路由、OpenAI 兼容入口、周期任务
cmd/mockupstream/     OpenAI 兼容 mock 中转站（零上游消耗地演练流式与故障转移）
internal/catalog/     目录抓取（FR-2.1）、免费判定规则 R1–R5（FR-2.2）、配额查询（FR-1.4）
internal/pool/        模型池：条目、状态机、newest-free-first 排序与过滤（FR-4/FR-5.1）
internal/gateway/     OpenAI 入口、模型改写、SSE 流式透传、首字节前重试（FR-5.3/5.6、FR-6.1）
internal/sched/       周期任务：互斥、手动触发、运行历史（FR-7.3/7.4/7.7）
internal/sse/         SSE 编解码（为 Anthropic 协议翻译预留）
docs/requirements.md  需求文档（FR-1~FR-12、NFR、数据模型、验收标准、决策记录）
docs/tech-spike.md    M0 技术验证报告与关键发现
scripts/m0-demo.sh    端到端可复现实验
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
make discover   # 真实目录抓取（公开端点，不耗推理额度）
make check-key  # 查询上游配额（不耗推理额度）
make run        # 起服务
```

## 开发约定（重要）

1. **写代码前先读 `docs/requirements.md` 对应 FR/NFR 条目**，实现时在注释或提交信息里
   引用编号（现有代码即如此，例如 `// FR-5.3 / FR-5.6 重试语义`）。
2. **测试是交付的一部分**：新增内部包/关键路径必须带 `_test.go`；涉及时序与并发
   的断言要**确定性**（参考 `internal/gateway/server_test.go` 的 gated mock：不用
   sleep 猜时序，而是用信号串起两段）。
3. **流式相关改动必须守住**：不得引入整体请求超时（会截断 SSE）；不得全量缓冲；
   不得在已向客户端写字节后重试（`commit()` 之后一律只记录并终止）。
4. **上游错误分级**：网关侧网络故障（DNS/连接/TLS）**不得**降低模型健康状态
   （FR-5.9，来自 M0 实测 F1）。
5. **不要消耗上游免费配额做验证**：优先用 `cmd/mockupstream`；真实目录抓取与
   `-check-key` 不消耗推理额度，可以放心跑。确实需要真实推理请求时，先说明再执行。
6. **单文件单职责**，导出符号写 doc comment；错误信息用 `%w` 包装。
7. 改动后至少跑 `make fmt vet test`。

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

## 历史（决策留痕）

本工作区原本是 **Mojo 开发工作区**；2026-09-20 定案改用 Go，Mojo 项目（uv +
`max[all]` 骨架）及全部 Mojo 工具残留物（`.pi/skills/`、`skills/`、mojo-docs 的
`.mcp.json`）已彻底删除。本仓现为纯 Go 项目。

Mojo 调研结论仍保留在文档中作为决策留痕：`docs/requirements.md` §8.1 与 §13 附录 A、
`docs/tech-spike.md` §4。若后续需要本地推理或自定义 GPU kernel，Mojo + MAX 仍是正确
选择，可作为独立项目重新引入。