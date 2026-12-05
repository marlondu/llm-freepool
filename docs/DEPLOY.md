# 部署方案（远程服务器）

本文记录 llm-api-gateway 在远程服务器上的部署形态、安装/升级流程、日常运维、
故障排查与加固建议。当前"实测"数据来自 2026-10-27 对 `root@123.57.151.189`
的真实升级与验证；该主机使用 root SSH 密钥免密登录。

---

## 1. 目标机现状（实测）

| 项 | 值 |
|---|---|
| 系统 | Ubuntu 24.04.5 LTS (Noble)，kernel 6.8.0-139-generic |
| 架构 / CPU | x86_64 / 2 vCPU |
| 内存 / 磁盘 | 1.7 GiB（可用 1.2 GiB）/ 40 GB（已用 2.8 GB） |
| 工具链 | **无 Go、无 Docker、无 Node**（因此走交叉编译 + 静态二进制） |
| init / 登录 | systemd（running）；root SSH 密钥免密登录 |
| 升级前服务 | `llm-api-gateway` `509c486` active/enabled；nginx active，反向代理已配置 |
| 防火墙 | ufw inactive，iptables INPUT ACCEPT |

因为目标机没有 Go 也没有 Docker，**不能**用 `make build` 在远端编译，也不能用
compose 编排。方案是本地交叉编译 → 传二进制 → 用项目自带的 `deploy/install.sh`
装成 systemd 服务（该脚本已支持"bin/ 下已有产物就跳过构建"）。

---

## 2. 部署后的形态

```
/opt/llm-api-gateway/            # 程序（root 拥有，0755）
    bin/gateway                  #   静态二进制，CGO_ENABLED=0
    bin/mockupstream             #   本地 mock 中转站（演练用）
    VERSION                      #   部署的构建身份
    README.md
/etc/llm-api-gateway/            # 只放密钥（root:llm-gateway 0750，服务**不可写**）
    env                          #   0640 root:llm-gateway —— 唯一放密钥的地方
/var/lib/llm-api-gateway/        # 状态与配置（llm-gateway:llm-gateway 0700）
    config.json                  #   0600 —— 配置在状态目录，理由见 §3.1
    pool.json  stats.json  keys.json  budget.json  users.json
    events.jsonl  requests.jsonl  tasks.jsonl
    gateway.lock  backups/
/etc/systemd/system/llm-api-gateway.service
用户 llm-gateway                 # --system --shell /usr/sbin/nologin
```

### 2.1 为什么配置不在 /etc

单元用 `ProtectSystem=strict`，除 `StateDirectory=` 之外**整盘对进程只读**。而管理面
改配置要走原子写（FR-12.6：`config.Save` → `store.Save`，先在同目录建
`config.json.tmp-XXX` 再 rename），需要配置所在**目录**可写。两者直接冲突：配置放
/etc 时，控制台每次保存都报

```
store: temp file: open /etc/llm-api-gateway/config.json.tmp-1382586159: read-only file system
```

而且这不止于挂载：即使解开只读挂载，`/etc/llm-api-gateway` 是 `0750`，组只有 `r-x`，
服务账户同样建不了临时文件。

两种修法里选了"配置移进状态目录"：

| | 方案 A：给 /etc 写权限 | **方案 B：配置进状态目录（采用）** |
|---|---|---|
| 单元 | 需加 `ReadWritePaths=` + 目录改 0770 | **不动**，`ProtectSystem=strict` 保持 |
| 凭据 | 目录可写 ⇒ 服务能 `unlink`+重建 `env`（改上游密钥/管理令牌） | `/etc` 只剩 `env`，root 拥有、服务**不可写** |
| 配置备份 | `/etc` 下建不了 `backups/`，改配置无备份 | 复用状态目录的轮转，已验证生成 `config-*.json` |
| 代价 | 凭据可被篡改 | `config.json` 归服务账户（0600）：被攻陷的进程可改写自己的配置 |

即 FR-9.1 的"路由策略"页在方案 A 之外原本**完全不可用**。

- 监听：**仅 127.0.0.1:8787**（systemd 单元里写死），外部访问走 SSH 隧道（见 §5）
- 资源：RSS 约 **14 MB**（冷启动 6.7 MB），状态目录 428 KB
- 开机自启：`systemctl enable` 已生效
- 崩溃保护：`Restart=on-failure` + `StartLimitIntervalSec=60 / Burst=5`

---

## 3. 安装与升级

### 3.1 首次安装 / 升级（幂等）

本地：

```bash
make check-scripts && make test          # 门禁：脚本卫生 + 单元测试
make build                               # 产出静态二进制，stamp 版本号
mkdir -p tmp/bundle/bin tmp/bundle/deploy
cp bin/gateway bin/mockupstream tmp/bundle/bin/
cp deploy/{install.sh,verify.sh,setkey.sh,llm-api-gateway.service} tmp/bundle/deploy/
cp config.example.json README.md tmp/bundle/
(cd tmp/bundle && tar czf ../bundle.tar.gz .)
scp tmp/bundle.tar.gz root@<host>:/tmp/
```

远端：

```bash
STAGE=~/deploy/llm-gateway; rm -rf $STAGE; mkdir -p $STAGE
tar xzf /tmp/bundle.tar.gz -C $STAGE
cd $STAGE && sudo ./deploy/install.sh
sudo systemctl restart llm-api-gateway
```

`install.sh` 的行为：已有 `bin/` 产物则跳过构建 → 安装二进制并把
`gateway version` 落盘为 `VERSION` → 幂等地创建用户/配置/env/单元 →
`daemon-reload` + `enable --now`。
**它不会覆盖已存在的 `config.json` 与 `env`**，所以升级不会丢密钥与配置。

若检测到旧路径的 `/etc/llm-api-gateway/config.json`，脚本只打印提示、**不删除**
（静默删运维的配置比留个副本更糟），确认新配置无误后自行 `rm` 即可。

### 3.2 填密钥（只经 stdin，不进 argv/历史/日志）

```bash
printf '%s' "$KEY" | ssh root@<host> 'sudo ~/deploy/setkey.sh openrouter openrouter'
```

`setkey.sh` 把 stdin 的内容交给 `gateway setkey -value -`，密钥经 AES-256-GCM
加密后写进 `/var/lib/llm-api-gateway/secrets.json`（密钥文件 `secrets.key` 单独
存放，均 0600，属主 `llm-gateway`）。**`/etc/llm-api-gateway/env` 不再放上游密钥**
（只剩 `GW_ADMIN_TOKEN`，D23）。密钥不出现在命令行参数里（否则会在目标机 `ps`
中可见一段时间），也不需要人工登录编辑。

> 教训（本次实测踩到）：`printf ... | ssh 'sudo sh -s' <<'HEREDOC'` 这种写法里
> **heredoc 会覆盖管道**，ssh 的 stdin 只有一个来源，密钥根本没送到。
> 辅助脚本要先 `scp` 上去，再单独用管道喂 stdin。

> 从 D23 之前的版本升级：旧的 `api_key_env` 写法仍然能加载。首次启动时，变量名
> 会被当作密钥名，值从环境变量搬进加密库，日志里会有一条
> `seeded the credential store from environment variables`。之后环境变量就不再
> 被读取，改密钥走 `setkey.sh` 或控制台。

---

## 4. 验证

一条命令覆盖全部关键面：

```bash
sudo /opt/llm-api-gateway/deploy/verify.sh     # 退出码 = 失败数
```

> 这个路径**在 2026-09-30 之前是不存在的**，而本文档一直这么写。一次真实部署照着敲
> 得到 `command not found`，当时差点误判成自己漏了步骤。原因是 `install.sh` 只往
> `$PREFIX` 装 `bin/` 与 `README.md`，`verify.sh` 只留在打包的临时目录里——而运维
> 收尾时临时目录早就没了。已修：`install.sh` 现在把 `verify.sh` 与 `setkey.sh` 一起
> 装进 `$PREFIX/deploy/`。
>
> **教训**：文档里出现的每条命令都应该是**在收尾那一刻真的能敲**的。写文档时用的是
> "我本地刚跑过的那条"，而不是"目标机上唯一存在的那条"。

它检查：构建身份 → systemd active+enabled → `check-config` →
`check-key`（不耗推理额度）→ `/healthz` `/readyz` → `/metrics` 公开且**不含凭据**
→ `/admin/api/*` 匿名 401 → API 匿名 401 → 状态文件存在且 0700/0600 →
监听套接字。

> `verify.sh` 之所以自己 `.` 一次 `env`：systemd 单元会读 `env`，但手动跑 CLI
> 不会。不加载就会看到"no credential is set"这种**假告警**，把排查引向不存在
> 的问题。

### 4.1 本次真实升级的验证结果（2026-10-27）

| 项 | 结果 |
|---|---|
| 构建身份 | `770602d (770602d9c8b0) go1.27.1`，静态链接 `CGO_ENABLED=0` |
| systemd | active + enabled，`NRestarts=0`，部署后无 warning 日志 |
| check-config | 0 error / 0 warning |
| check-key | `label=sk-or-v1-32d...a4d free_tier=false remaining=3.0000 limit=3.0000`；不耗推理额度 |
| 池状态 | 20 个条目：15 available / 2 degraded / 3 quarantined；重启后保留 |
| 完整验证 | `/opt/llm-api-gateway/deploy/verify.sh` 全部通过 |
| 公网反代 | `http://123.57.151.189/healthz` 与 `/readyz` 均 200，版本为 `770602d` |
| count_tokens | 匿名请求 401；认证后、未声明上游能力时返回 503 `count_tokens_unavailable`，未调用推理 |
| SSH | `BatchMode=yes` 下 root 密钥免密登录成功 |
| 安全面 | 匿名 `/admin/api/*` 与推理均 401；`/metrics` 无凭据；状态文件 0600/0700 属主 `llm-gateway` |
| 配置与隔离 | 状态目录和配置可写，`/etc/llm-api-gateway` 对服务账户不可写；已有配置与密钥未被升级覆盖 |
| 回滚 | 旧二进制、VERSION、deploy 脚本和 systemd unit 备份在 `/root/deploy-backups/509c486-20261027154119` |

`/admin/` 匿名返回 200 是**设计如此**：那只是控制台的静态外壳（8.5 KB HTML，
不含任何数据），数据全部来自需要令牌的 `/admin/api/*`。

### 4.2 本次真实升级的验证结果（2026-11-11，具名策略）

升级内容：具名路由策略（FR-4.7）的配置、路由、管理 API 与控制台两栏编辑页。
沿用 §3.1 的交叉编译 + `install.sh` 流程，已有 `config.json` 与 `env` 未被覆盖
（升级前另存了 `/root/config.json.bak-20261111210304`）。

| 项 | 结果 |
|---|---|
| 构建身份 | `89d48f9 (89d48f9179c5) go1.27.3`，`GOOS=linux GOARCH=amd64`，静态链接 |
| check-scripts / test | 本地通过（含 `internal/admin` 能力矩阵与策略 API 用例） |
| systemd | active + enabled，重启后无 warning 日志 |
| check-config | 0 error / **1 warning**：`source modelscope no credential is set`；这是该源未配密钥的既有状态，与本次升级无关 |
| check-key | openrouter `remaining=3.0000 limit=3.0000`；modelscope 目录公开、凭据待首次请求验证；均不耗推理额度 |
| 完整验证 | `sudo /opt/llm-api-gateway/deploy/verify.sh` 全部通过，退出码 0 |
| 公网反代 | `/healthz`、`/readyz` 200，版本 `89d48f9`；`/admin/` 200 |
| 策略 API | `GET /admin/api/policies` 返回 `default=auto`，`policies[0]` 为内建 `auto`（不可删除） |
| 安全面 | 匿名 `/admin/api/*` 与推理均 401；`/metrics` 无凭据；状态文件 0600/0700 属主 `llm-gateway` |
| 回滚 | 如需回退到 `fe8d6d8`，重新部署该版本的 bundle 即可；旧二进制不认识 `policies` 键，回退前先确认配置里尚未写入具名策略 |

### 4.3 本次真实升级的验证结果（2026-11-12，Responses API）

升级内容：`POST /v1/responses`（FR-6.11 / D21）——按请求与流式事件在网关内翻译到 Chat
Completions，指针路径状态化 SSE 转换；不涉及配置、管理面或密钥。沿用 §3.1 的交叉编译 +
`install.sh` 流程，已有 `config.json` 与 `env` 未被覆盖
（升级前另存了 `/var/lib/llm-api-gateway/config.json.bak-20261112231718`；`install.sh` 也只新增
`/opt/llm-api-gateway/deploy/` 里的 verify.sh / setkey.sh）。

| 项 | 结果 |
|---|---|
| 构建身份 | `2c290cd (2c290cdba9ef) go1.27.3`，`GOOS=linux GOARCH=amd64`，静态链接 |
| check-scripts / test | 本地通过（`internal/responses`、`internal/translate`、`internal/gateway`） |
| systemd | active + enabled，重启后 `NRestarts=0`，无 warning 日志 |
| check-config | 0 error；直接跑（不 sourcing `env`）3 warnings，加载 `env` 后 **0/0**——warnings 是 CLI 不读环境文件造成的假告警，与服务实际持有密钥无关 |
| check-key | openrouter `catalog=468 usable=468`；modelscope `catalog=38 usable=36`；均不耗推理额度；`credential_verified=false` 是未送真实请求、只有目录抓取的预期结果 |
| 完整验证 | `sudo /opt/llm-api-gateway/deploy/verify.sh` 全部通过，退出码 0 |
| 公网反代 | `http://123.57.151.189/healthz`、`/readyz` 200，版本 `2c290cd`，`ready=true`（models=60，pool available=16 / candidate=28 / degraded=4 / quarantined=12） |
| Responses 冒烟 | 匿名 `POST /v1/responses` → **401 `missing_api_key`**；认证后 `previous_response_id` → **400 `unsupported_previous_response_id`**、`store:true` → **400 `unsupported_store`**。为避免消耗上游推理额度，未在升级后打真实 Responses 调用；本地 SDK 冒烟（非流式/流式/函数调用/拒绝）已随 26/26 验收套件通过。冒烟用的一次性密钥已撤销（`key_470daab97290`，`revoked`） |
| 安全面 | 匿名 `/admin/api/*` 与推理均 401；`/metrics` 无凭据；状态文件 0600/0700 属主 `llm-gateway`；`/etc/llm-api-gateway/env` 对服务账户不可写 |
| 回滚 | 如需回退到 `89d48f9`，重新部署该 bundle 即可；Responses 只是不认识的路由（404），不会影响 chat/messages 与 `policies` |

---

## 5. 访问方式

默认只听 127.0.0.1。三种可用路径，按推荐顺序：

**当前这台机器用方式 2**（nginx，公网 IP，明文 HTTP），方式 1 保留作为应急通道。

1. **SSH 隧道**（管理面专用，无需开放端口）

   ```bash
   ssh -N -L 8787:127.0.0.1:8787 root@123.57.151.189
   # 浏览器打开 http://127.0.0.1:8787/admin/ 即为控制台
   ```

2. **反向代理**（推理流量走公网；当前 HTTP，可选 TLS）—— 见 §5.1

3. 改单元里的 `-bind` 直接对外监听 —— **不推荐**：等于把一个能花你上游额度的
   端点直接暴露在无 TLS 的明文链路上。

### 5.1 nginx 反向代理（已部署）

```bash
sudo ./deploy/nginx/install-deps.sh                    # nginx + certbot(snap, 需 >= 5.4)
sudo ./deploy/nginx/issue-cert.sh 123.57.151.189         # 先 staging 再生产
```

| 项 | 值 |
|---|---|
| 对外地址 | `http://123.57.151.189/v1`（**明文 HTTP，未启用 TLS**） |
| 暴露路径 | `/v1/*`、`/admin/*`、`/healthz`、`/readyz`、`/metrics` |
| 未暴露 | 其余路径 → 404（防止网关新增端点时被顺手发布） |
| 鉴权 | `/v1/*` 需客户端密钥；`/admin/*` 需 `GW_ADMIN_TOKEN` + CSRF 头 |
| 限流 | 推理每 IP `30r/s` burst 20；管理面 `5r/s` burst 10；超限 **429** |
| 审计日志 | `/var/log/nginx/llm-api-gateway.access.log` 含 `model` / `src` / `attempts` / `rid` |
| 监听 / 防火墙 | 仅 22 / 80 在听；UFW 当前为 **inactive** |
| TLS | 未配置，443 连接拒绝；旧证书有效期说明已过期，不能作为当前状态依据 |

**当前是明文 HTTP，这是运维方的选择，不是疏漏。** 代价写在配置注释里，这里再列一次：

- 客户端 API key 明文过公网 → 链路上的任何一跳（ISP、开放 Wi-Fi、中间盒子）都能抓走并
  消费你的上游额度；
- `/admin/*` 已公开，管理令牌同样明文 → 拿到即可接管控制台与配置；
- 强制 TLS 的客户端（Claude Code 对公网地址直接拒 `http://`，且没有跳过校验的开关）
  连不上。

可接受的前提是流量可信（专线 / VPN / 内网），或者这把密钥视为一次性、可随时轮换。

**要启用 TLS**：先重新签发一张当前有效的 IP 证书，再把
`deploy/nginx/tls-server-block.conf` 里的 `server{}` 加入站点配置；最后执行
`sudo nginx -t && sudo systemctl reload nginx`。不要继续依赖旧配置注释里的证书日期。

`/v1/models` 等路径在 HTTPS 下同样可用，无需改动网关。

**为什么必须用 IP 证书而不是自签**：本生态的客户端会拒绝不受信任的证书（Claude Code
对非回环地址直接拒绝 http://，也没有跳过 TLS 校验的开关）。自签等于必须关掉客户端
那道保护 API key 的安全检查。IP 证书让**不需要任何域名**也能拿到受信任证书。

**6 天证书是自动化问题，不是配置问题**：IP 证书只能用 `shortlived` 档案，所以 80 端口
必须**永久**保留 ACME http-01 路径（最终配置里它没有退化成纯 301，就是为此）；简化成
跳转会让续期失败，一周后站点直接不可用。`deploy/verify.sh` 每次都检查证书剩余天数与
80 端口 challenge 响应。

**流式三件套**（配错会让 SSE 从"正常"变成"卡住"）：

```nginx
proxy_buffering off;        # 否则分块被合并成最后一次性到达
proxy_read_timeout 3600s;   # nginx 默认 60s，会砍断长回答
chunked_transfer_encoding on;
```

---

## 6. 日常运维

```bash
# 状态与健康
sudo systemctl status llm-api-gateway
sudo journalctl -u llm-api-gateway -f
curl -sS http://127.0.0.1:8787/healthz

# 池 / 探测 / 上游配额（后两者不耗推理额度）
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway pool -config /etc/llm-api-gateway/config.json -state-dir /var/lib/llm-api-gateway
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway check-key -config /etc/llm-api-gateway/config.json

# 客户端密钥（服务运行中执行也安全：1 秒内生效，状态文件属主不变）
sudo /opt/llm-api-gateway/bin/gateway keys -config /etc/llm-api-gateway/config.json \
  -state-dir /var/lib/llm-api-gateway -action create -label laptop -allow '*'

# 配置变更走管理 API/控制台（立即生效并落盘）
curl -X PUT -H "Authorization: Bearer $GW_ADMIN_TOKEN" -H 'X-Gateway-CSRF: 1' \
  -H 'Content-Type: application/json' -d @policy.json \
  http://127.0.0.1:8787/admin/api/policy

# 改配置文件本身（注意路径在状态目录，不在 /etc），改完需 restart
sudo -u llm-gateway nano /var/lib/llm-api-gateway/config.json
sudo systemctl restart llm-api-gateway
```

注意两个"内存 vs 磁盘"的差异，都是设计而非故障：

- 内存态比磁盘态**领先最多 30 秒**（状态落盘周期）。`/admin/api/status` 报
  `pool.available=19` 而 `pool` CLI 报 `available=18 candidate=1` 时，等一个周期
  两者会一致。
- `/admin/api/requests`（路由轨迹）是**内存环形缓冲**，重启即清空；池内
  `CALLS/OK%/p50` 统计则**持久化**在 `pool.json` 与 `stats.json`。

### 6.1 审计事件（events.jsonl）

**每一次管理写操作**都追加一行 JSON 到 `/var/lib/llm-api-gateway/events.jsonl`。
查询方式（两种等价）：

```bash
# CLI（不需要 HTTP）
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway events \
  -config /var/lib/llm-api-gateway/config.json -since 24h
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway events -since 168h -route keys -json

# 管理 API
curl -s -H "Authorization: Bearer $GW_ADMIN_TOKEN" \
  "http://127.0.0.1:8787/admin/api/events?since=24h&limit=50"
```

一行事件的真实样子：

```json
{"at":"2026-09-28T07:55:08.853409813+08:00","actor":"anonymous","method":"POST",
 "route":"/admin/api/keys","path":"/admin/api/keys","status":401,
 "result":"denied","ip":"127.0.0.1"}
```

运维须知：

- **只有写操作和被拒绝的写操作会入账**，读操作不会。控制台每几秒轮询一次，
  记读操作会把真正的变更淹掉。
- `actor` 是**标签**（`token` / `session` / `anonymous`），**不是凭证**。文件里
  永远不会出现密钥、口令、请求或响应正文（FR-10.3）——`grep '"actor":"token"'`
  命中的是标签，不是 token 本身。
- `result` 为 `denied` 的行是**有人在猜管理口令**的信号，配合 nginx 的
  `/admin/` 限速（5r/s）一起看。匿名请求记为 `anonymous`，带错误 token 的请求
  记为 `token`——服务端确实分不出二者，而分不出正是这条记录有价值的原因。
- 文件按大小轮转（默认 8 MiB，文件名为 `events-<UTC 时间戳>.jsonl`），按保留期
  过期（默认 **30 天**，注意与请求回溯的 7 天不同），另有 32 个文件的上限，
  合计占用不超过约 256 MiB。**跨轮转文件仍可按时间检索**。
- 输出里的 `warning: N unreadable line(s) skipped` 表示某次崩溃把一行写坏了。
  这不是故障要修，而是告诉你**审计轨迹有缺口**——跳过而不是整体读不出来，
  是为了让其余记录在正需要的时候仍然可用。
- 保留期与阈值在 `config.json` 的 `security.event_retention_days` /
  `security.event_max_bytes` 调整。

### 6.2 请求轨迹（requests.jsonl）

每服务一个请求，追加一条**路由元数据**到 `requests.jsonl`：请求 id、请求的模型名、
最终选中的模型、候选打分、每次尝试及其结果、延迟、TTFT、调用密钥、状态码。

查询方式：

```bash
# 客户端报错时给的 id 是什么
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway requests -id req_1756363210123456789
# 某个模型最近怎么样（含失败）
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway requests -since 24h -model gpt-4o
# 只看 502
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway requests -since 7d -status 502
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway requests -since 168h -json

# 管理 API（与 CLI 同一批文件）
curl -s -H "Authorization: Bearer $GW_ADMIN_TOKEN" \
  "http://127.0.0.1:8787/admin/api/requests?since=24h&status=502"
curl -s -H "Authorization: Bearer $GW_ADMIN_TOKEN" \
  "http://127.0.0.1:8787/admin/api/requests/req_1756363210123456789"
```

运维须知：

- **`X-Request-Id` 就是这里的 `request_id`**。客户端在响应头里拿到它，运维把它当成
  投诉凭据来查即可——**重启后仍然查得到**，因为网关启动时会把最近的记录读回内存环。
- **正文不落盘**（FR-10.3）。字段全是路由元数据；`grep '"messages"' requests*.jsonl`
  无命中，`deploy/verify.sh` 的 "trace no bodies" 一项会持续检查这一点。
- **落盘是缓冲的，不是每条 fsync**。已接收的记录立刻进 page cache（进程崩溃不丢），
  由 persist 定时任务（默认 30 秒）落盘。**只有机器断电可能丢最后一个间隔**；正常
  `systemctl restart` 会先 flush，什么都不丢。这是为了不在每个请求前放一次磁盘往返
  （NFR-1）。
- 输出里的 `warning: N unreadable line(s) skipped` 表示某次崩溃把一行写坏了——是告诉你
  **轨迹有缺口**，不是要修的故障。
- 保留期 **7 天**（D11，与审计流的 30 天不同），按大小轮转（默认 8 MiB）+ 文件数上限
  （32）。实测 **990 B/条**：线上真实速率下 7 天约 160 KB，1000 请求/天约 6.9 MB。
- 阈值在 `config.json` 的 `security.trace_retention_days` /
  `security.trace_max_bytes` 调整。

### 6.3 任务运行历史（tasks.jsonl）

回答的是运维最常问的那个问题：**"我不在的时候有东西坏过吗"**。

```bash
# 只看失败（跨重启有效）
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway tasks -failed -since 168h
# 某个任务最近的运行
sudo -u llm-gateway /opt/llm-api-gateway/bin/gateway tasks -job probe -since 24h

# 管理 API
curl -s -H "Authorization: Bearer $GW_ADMIN_TOKEN" \
  "http://127.0.0.1:8787/admin/api/tasks?failed=true&since=168h"
```

**落盘策略不是"全部落盘"**，这一点值得知道，否则会以为文件丢了记录：

- **失败一律落盘**，无论哪个任务——这才是跨重启要留住的东西。
- **成功的 `Quiet` 任务不落盘**。`keys` 任务每秒跑一次，全落就是每天 86,400 条；
  `Quiet` 的含义就是"这个任务自己认为成功不值得写一行日志"，写进运维会读的文件
  等于让那个决定变成谎言。**它的失败仍然落盘。**
- **成功的非 Quiet 任务落盘**（discover / probe / persist，小时级）。

**内存里的 `histCap` 历史（50 条）现在只是快路径**：它每秒就被 `keys` 的运行刷掉一轮，
而 `?failed=true` 或带过滤的查询会自动回落到磁盘，所以"内存里没有"不再等于
"没有这条记录"。控制台轮询（不带参数）走内存。

保留期 **7 天**，阈值在 `config.json` 的 `security.job_retention_days` /
`security.job_max_bytes` 调整。
- 内存环（`security.route_log_size`，默认 200）**重启即清空**，但它只是快路径：查询
  会自动回落到磁盘，所以"内存里没有"不再等于"没有这条请求"。

---

## 7. 崩溃恢复与跨文件一致性

这一节回答 FR-13.7 要求的那个问题：**一次崩溃之后，磁盘上可能出现哪些组合，各自会怎样，
以及会不会自愈。** 结论先说：**单文件原子，跨文件不原子，而且跨文件不一致是设计而非缺陷
——因为一次落盘只写一个面。**

### 7.1 状态目录里每个文件是什么

`/var/lib/llm-api-gateway/`（实测形态，2026-09-28）：

| 文件 | 谁写 | 写入方式 | 丢失 / 损坏的后果 | 自愈路径 |
|---|---|---|---|---|
| `pool.json` | persist 任务（**冷面**） | 原子写 + 7 份备份 | 池的身份、能力、健康、`state` 全部丢失 | 读备份；仍不可读则**只告警并以空池继续**（NFR-2），下一次 `discover` 重建 |
| `stats.json` | persist 任务（**热面**） | 原子写 + 7 份备份 | 全部统计与**熔断器**归零 | 读备份；仍不可读则**只告警**，用冷面启动（统计归零），见 §7.3 组合 2 |
| `budget.json` | persist 任务 | 原子写 + 7 份备份 | 当日探测配额计数归零 → **当天可能探测超预算，会碰到真实额度** | 读备份；仍不可读则计数归零 |
| `keys.json` | persist 任务 / 密钥管理面 | 原子写 + 7 份备份 | **拒绝启动**（刻意，见 §7.3 组合 4） | 报错里给出 `chown` 命令；修好后重启，或删除以零客户端密钥启动 |
| `config.json` | 管理面保存 | 原子写，**带缩进**（人读） | 回到上一次保存的配置 | rename 原子，不存在"半份配置"；手改坏了会在校验阶段**拒绝启动** |
| `admin-token` | 首次启动生成一次 | 一次性写入 | 重新生成 → 运维手上的旧令牌失效 | 从 `/etc/llm-api-gateway/env` 读取则完全不受影响（推荐做法） |
| `users.json` | persist 任务 / 用户管理面 | 原子写 + 7 份备份 | **拒绝启动**：谁持有 admin 角色必须已知 | 报错里给出 `chown` 命令。**不要删它来绕过**——那会丢掉全部账户，T7 落地后网关还会**新建一个 admin**，那是提权而不是修复 |
| `gateway.lock` | 启动 / 退出 | 覆盖写 | 无 | 读方检查 PID 是否存活；下次启动覆盖 |
| `events.jsonl` | 审计钩子（管理写操作） | **只追加**，非原子 | 崩溃留下半行 | 跳过该行并计入 `skipped`，API 与 CLI 都报出 |
| `requests.jsonl` | 请求路径（缓冲，persist 落盘） | 只追加 | 同上 | 同上 |
| `tasks.jsonl` | 调度任务 | 只追加 | 同上 | 同上 |
| `backups/` | 每次覆盖前复制 | — | 无 | 每个状态文件保留最近 7 份 |

### 7.2 原子性的确切边界

- **单文件是原子的**：临时文件 → `fsync` → `rename` → `fsync` 目录。读者永远看到完整的旧
  版本或完整的新版本，**不会看到半份**。这是 `internal/store` 的保证。
- **跨文件不是原子的，也不追求原子**。因为一次 persist tick **只写一个面**：
  - 冷面需要更新（发现、探测、状态迁移、运维操作）→ 写 `pool.json`，**并且**在同一次调用里
    紧接着写 `stats.json`；
  - 只有统计动了（每个请求）→ 只写 `stats.json`。
- **两个面的写入顺序是"先冷后面"，这是有保证的，而且有测试钉住**：
  `TestSavePoolWritesColdBeforeHot`（把热面路径堵住，断言冷面文件已经落盘）与
  `TestSavePoolColdWriteFailurePreventsTheHotWrite`（把冷面路径堵住，断言热面**没有**被写）。
  顺序反过来的话，崩在两次写之间会让**统计比身份活得更久**——一个已删除的模型可能带着
  自己的统计复活。

由此得到两条可以依赖的事实：

- `stats.json` 的时间戳**经常比 `pool.json` 新**（安静 tick 只写热面）。这不是异常。
- `stats.json` 也可能**比 `pool.json` 旧**（冷面写完、热面写失败或中途崩溃）。

线上实测的两种形态，可以用来判断"是哪种 tick"：

```
# 冷面 tick：两个面连着写，时间戳相差几毫秒
pool.json   2026-09-28 17:31:25.649628704 +0800
stats.json  2026-09-28 17:31:25.655628913 +0800    ← 6 ms，典型的冷面 tick

# 热面 tick：只有 stats.json 动，pool.json 保持上一次冷面写入的时间
```

相差几毫秒 = 一次冷面 tick（发现/探测/状态迁移/运维操作）；相差几分钟 = 中间全是只有统计
变动的请求。

### 7.3 崩溃点 → 可能出现的组合 → 会怎样

| # | 崩溃点 | 磁盘上的组合 | 后果 | 自愈 / 需要人做 |
|---|---|---|---|---|
| 1 | 冷面写完、热面未写 | 新身份 + 旧统计；新条目统计为 0；已删条目的统计残留 | 统计偏旧 | **自动**：合并时冷面没有的统计直接丢弃，冷面没有的热面记录不进入池；统计由后续请求自然重建 |
| 2 | `stats.json` 丢失且无可用备份 | 池的身份/健康完整，**全部统计与熔断器归零** | **已跳闸（tripped）的模型重新成为路由候选**，会再失败几次才重新跳闸；成功率信号归零，路由权重回落到"最新" | **自动**（刻意选择：坏掉的统计不值得赔上整个池）。`journalctl` 里有 `pool statistics unreadable, continuing without them`；熔断由 `MinSamples` 重新触发 |
| 3 | `budget.json` 丢失 | 探测配额计数归零 | **当天可能探测超预算，消耗真实上游额度** | 自动（计数从零重新累计）。**这是唯一一处一致性缺口会碰到钱**，所以 §7.4 把它列为已知缺口 |
| 4 | `keys.json` 损坏或不可读 | 密钥集不可信 | **拒绝启动** | 人：按报错里的 `chown llm-gateway:llm-gateway .../keys.json` 修好，或删除以零密钥启动。**为什么这么严**：带着回滚的密钥集运行 = 备份之后撤销的密钥会复活。注意**从备份恢复也不算通过**——`store.Load` 回退成功时仍然返回错误，所以"悄悄回滚"不会发生 |
| 5 | `config.json` 半写 | 不可能 | — | `rename` 是原子的。手工改坏 JSON 会在校验阶段拒绝启动，而不是静默用默认值 |
| 6 | 三个 `.jsonl` 崩在半行 | 末尾一行不完整 | 该条记录丢失 | **自动**：跳过并计入 `skipped`；`gateway events/requests/tasks` 会打印 `warning: N unreadable line(s) skipped`，API 也有 `skipped` 字段 |
| 7 | 轮转崩在 `rename` 之后、重新 `open` 之前 | 活动文件不存在 | 无 | **自动**：`Open` 重建活动文件；已轮转出去的文件仍可读 |
| 8 | 服务与 CLI 同时写同一状态目录 | 两个写者 | **明确不支持** | 人：`lock` 文件只打印警告不阻止；`liveOwner` 会报 `another gateway is running…`，CLI 的改动只落盘不影响在服务的路由 |

### 7.4 已知缺口（明确不做的事）

- **两个面之间没有任何校验。** `pool.json` 和 `stats.json` 各带一个 `saved_at`，但**没有任何
  代码比较它们**，也没有共享的 epoch、revision 或校验和。所以偏移**只能被容忍，不能被
  检测**——§7.3 组合 1 和 2 之所以能自愈，正是因为不需要检测。缺口由
  `TestNeitherPlaneCarriesAValidationStamp` 钉在测试里：它断言两个面仍然写 `saved_at`
  （文档需要跟着更新时会失败），也断言一个 72 小时前的热面能被无声地读进来。
  **什么时候该补**：D13 的阶段 B 触发条件之一就是"需要跨时间聚合"，那时偏移检测会比现在
  便宜得多，因为已经有事务边界了。
- **`config.json` 不在 persist 任务的路径里**：管理面保存是独立的一次原子写。它与池之间
  没有任何一致性关系，也不该有。
- **单写者假设**：没有文件锁。`gateway.lock` 是提示，不是互斥。

### 7.5 怎么判断当前是否健康

```bash
# 部署后校验（含 state/events/tasks/trace 三项可写性与"无正文"检查）
sudo bash ~/deploy/llm-gateway/deploy/verify.sh

# 落盘是否在动：两个面的时间戳不同是正常的（一次只写一个面）
sudo stat -c '%n  %y' /var/lib/llm-api-gateway/pool.json /var/lib/llm-api-gateway/stats.json

# 有没有从备份恢复过（store.Load 回退成功时也会打这条）
sudo journalctl -u llm-api-gateway --since today --no-pager \
  | grep -E 'recovered from|unreadable|continuing without'

# 三个历史文件里有多少行读不出来（崩溃缺口）
G=/opt/llm-api-gateway/bin/gateway
C=/var/lib/llm-api-gateway/config.json
sudo -u llm-gateway $G events   -config $C -since 24h
sudo -u llm-gateway $G requests -config $C -since 24h
sudo -u llm-gateway $G tasks    -config $C -failed -since 168h
```

**注意 `-config` 不能省**。CLI 找不到配置文件时会**静默使用一个合成的单源配置**
（`no config file; using synthetic single-source config`），状态目录也就落到当前工作目录
而不是 `/var/lib/llm-api-gateway`——命令仍然"成功"，但查的是另一份数据。凡是在
`/var/lib/llm-api-gateway` 之外的工作目录里跑，都必须显式给 `-config`（`-state-dir`
同理，缺省取配置里的 `state_dir`）。

## 8. 故障排查（本次实测踩到的真实故障）

| 症状（日志原文） | 根因 | 处置 |
|---|---|---|
| `could not reload the api keys file ... permission denied; recovered from keys-*.json`，随后**每秒重复**；新密钥 401 | 曾用 `sudo gateway keys -action create`，原子写把 `keys.json` 变成 root 拥有，服务读不到 | **已修复**（`447f468`）：状态文件继承状态目录所有者；告警按错误内容去重；权限变化纳入变更检测。仍出现时按提示 `chown llm-gateway:llm-gateway /var/lib/llm-api-gateway/keys.json` |
| `error: load api keys: ...recovered from ...` + `restart counter is at 7` | 启动时密钥文件不可读且只能回退备份。这是**刻意**的致命错误：宁可拒绝启动，也不带着回滚的密钥集运行（否则备份之后撤销的密钥会复活） | 已把错误信息改成给出具体 `chown` 命令；单元加了 `StartLimitBurst=5`，5 次/分钟后进入 failed 可见状态。修好文件后 `systemctl restart` |
| `store: temp file: open /etc/.../config.json.tmp-XXXX: read-only file system` | 单元的 `ProtectSystem=strict` 让 /etc 对进程只读，而管理面改配置要原子写。控制台"路由策略"页因此**每次保存都失败** | **已修复**：配置移到 `/var/lib/llm-api-gateway/config.json`（状态目录本就可写），`/etc` 只留 `env`。`sudo deploy/verify.sh` 的 "config persistence" 一节会持续检查这一点 |
| `Permission denied`（在 /etc 下 touch） | `/etc/llm-api-gateway` 是 0750 root:llm-gateway，服务账户无写位 | **这是期望的隔离**：凭据目录必须只读。需要改配置请用状态目录里的那份 |
| `unknown log format "gateway"` / `unknown directive "http2"` | `log_format` 未定义；`http2 on;` 是 nginx 1.25.1+ 的写法，Ubuntu 24.04 的 1.24 不认 | 用 `listen 443 ssl http2;` 旧式写法；`log_format` 必须在 `http` 块内声明。两者都由 `nginx -t` 在 `reload` 前拦下
| 一周后客户端突然全部连不上（仅在启用 TLS 时） | 6 天 IP 证书续期失败：80 端口的 ACME 路径被改成纯跳转，或 certbot timer 停了 | `sudo deploy/verify.sh` 的 certificate / acme 项会报；检查 `systemctl list-timers | grep certbot` |
| `verify.sh` 报 `admin console ... config says blocked but /admin/ answered HTTP 200` | 站点配置里的 `verify: admin-console=` 标记与实际行为不符 | 标记是这套检查的依据；改行为就改标记（或删掉对应 location） |
| `verify.sh` 报 `https healthz -> HTTP 000, ssl_verify=1` 且地址是 `172.17.x` | 公网 IP 是 EIP/NAT，本机唯一接口地址是 Docker 网桥；证书签给公网 IP，连网桥会名称不匹配 | verify.sh 现在会校验"是否为公网地址"并依次尝试多个回显服务；必要时 `PUBIP=x.x.x.x sudo deploy/verify.sh`
| `check-config` 报 "no credential is set" / "GW_ADMIN_TOKEN is unset"，但服务明明正常 | 手动跑 CLI 不会读 `/etc/llm-api-gateway/env`（只有 systemd 读） | 用 `sudo deploy/verify.sh`（会自己加载 env），或 `. /etc/llm-api-gateway/env` 后再跑 |
| `./deploy/install.sh: 8: set: Illegal option -o pipefail` | 该脚本是仓库里唯一没有 shebang 的脚本，裸执行时落到 `sh`(dash) | **已修复**（`3203c78`）：补 shebang，并加 `make check-scripts` 挂进 `make test` 防回归 |
| `label=sk-or-v1-32d...a4d` 出现在日志/响应里 | OpenRouter 的 `/key` 把凭据放在 `label` 字段返回（截断形式） | **已加固**（`6a03697`）：中转站自报字段按不可信输入脱敏，已截断的原样保留、可疑形状用 `upstream.Mask` |
| 偶发 `content: null` 而 `finish_reason: length` | 上游在 `max_tokens` 用尽前只输出了思考块、还没产出正文。网关按 FR-6.4 原生直通原样透传 | 不是故障。调大 `max_tokens` 即可（实测 24 → null，64 → 正常文本）。另外注意上游可能用 `reasoning`/`reasoning_details` 而非 OpenAI 的 `reasoning_content` 字段名，客户端需自行兼容 |

---

## 9. 安全现状与建议

**已经做到的**（无需再动）：

- systemd 硬化：`NoNewPrivileges` / `PrivateTmp` / `PrivateDevices` /
  `ProtectSystem=strict` / `ProtectHome` / `RestrictAddressFamilies` /
  `SystemCallFilter=@system-service` / `UMask=0077` —— 进程除出站 TCP 外不需要
  任何特权
- 密钥只来自环境变量，落在 `env`（0640 root:llm-gateway）；状态文件 0600 属主
  `llm-gateway`，状态目录 0700
- 客户端 API 必须带密钥（`require_client_key=true`，实测匿名 401）；管理 API 需
  `GW_ADMIN_TOKEN`；`/metrics` 与 `/healthz` 是唯一公开面，且不含敏感值
- 服务账户是 `--system` + `nologin`

**后来补上的**（相对本文早期版本）：

- root SSH 密钥免密登录已验证（`BatchMode=yes`），无需交互式口令
- 客户端密钥已限速：`rpm=20`（对齐上游免费档上限）+ `daily_token_cap=150000`
- 旧的无限制密钥已撤销（其明文曾出现在对话记录里，不宜继续有效）
- 公网访问日志带 `X-Gateway-*` 审计字段，可回答"这次请求到底用了哪个模型"

**仍建议补的**（按性价比排序）：

1. **启用 TLS 与防火墙**：当前公网管理面和推理面均为明文 HTTP，UFW 为 inactive。
   先限制暴露面，再签发有效证书并启用 443。
2. **证书续期监控**：启用 TLS 后，把 `verify.sh` 的 certificate 检查挂到 cron，
   或对 `/healthz` 做外部探活。
3. **状态备份**：`/var/lib/llm-api-gateway` 只有轮转副本。
   加一条每日 cron 打包到异地，密钥文件 `env` 单独加密备份。
4. **磁盘水位告警**：状态目录会缓慢增长（探测轨迹、备份轮转），当前用量可忽略，
   但 40 GB 的盘值得一条 80% 告警。
5. **上游额度告警**：`check-key` 可读到 `limit_remaining`。免费额度耗尽会表现为
   大量 429/402 与熔断，建议把 `gateway_pool_entries{state="quarantined"}` 与
   请求失败率接进告警。
6. **给探测设上限**：`probe.daily_l2_limit_per_source`（当前 10）是唯一会花额度的
   开关。OpenRouter 侧 L1 免费（端点统计）所以大多数探测不花钱，但 L2 会。
7. 若日后要接 ModelScope：先 `export MODELSCOPE_API_KEY=...` 写进 `env`，再把
   `config.json` 里那个源 `enabled: true`，并复核 L2 预算（该站无 L1，每次探测
   都花额度）。见 `docs/SOURCES.md`。

---

## 10. 已知限制

- 目标机无 Go/Docker：升级必须走交叉编译（`make build` 的静态产物）；Docker 路径
  （`make docker`）未在该机验证。
- 网关不终止 TLS：对外暴露必须配反代，或走 SSH 隧道。
- `/admin/api/requests` 的内存环（`security.route_log_size`，默认 200）重启清空；**落盘
  轨迹不受影响**（见 §6.2），所以按 id / 模型 / 状态 / 时间的查询跨重启有效。
- 静态二进制 + `-trimpath` 使崩溃栈不含路径信息（换来可复现构建与更小依赖面）。
- 免费额度型源（如 ModelScope，`R6:source_free_tier`）超额后会失败；`R1/R2/R3`
  是价格为零的真免费。两者语义差别见 `docs/SOURCES.md` §5。
