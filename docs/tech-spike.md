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
go run ./cmd/gateway -discover -top 10

# G2b（读取上游配额，同样不消耗推理配额）
go run ./cmd/gateway -check-key

# G3 + G4（本地 mock，零上游消耗）
./scripts/m0-demo.sh
```

---

## 2. 已落地的实现（垂直切片）

```
cmd/gateway/          服务进程：目录发现、池、路由、OpenAI 兼容入口、周期任务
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
$ go run ./cmd/gateway -discover -top 5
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

$ go run ./cmd/gateway -check-key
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

## 6. 下一步（M1）

1. 池持久化（`state/pool.json` 原子写 + 备份轮转）。
2. 探测状态机：L0/L1/L2 + 每日预算守卫 + 指数退避隔离（FR-3），默认 `require_probe_pass`。
3. 按错误类型区分惩罚（F1/F4），源级多 key 与 `rpm_limit` 令牌桶。
4. 网关自身鉴权（`gw-` key，SHA-256 存储）。
5. `go test -race` 纳入 CI，补 `internal/sse` 与 CLI 层的测试。