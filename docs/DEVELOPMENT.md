# 开发指南

本项目开发与验证的完整约定见仓库根 `AGENTS.md`（开发流程、代码规范、测试与并发约定）。
本文聚焦：环境准备、构建、测试与验收、控制台开发、版本与发布。

## 环境要求

- **Go 1.27.1+**（`go.mod` 声明 `go 1.27.1`）：

  ```bash
  curl -LO https://go.dev/dl/go1.27.1.linux-amd64.tar.gz
  sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.27.1.linux-amd64.tar.gz
  export PATH=$PATH:/usr/local/go/bin     # 建议写入 ~/.bashrc（仅对交互式 shell 生效）
  ```

- 控制台（Vue 3 + Vite）需要 Node；`make web` 会编入二进制。
- `bash -n` 检查脚本；本项目 Go 侧零第三方依赖（`web/` 除外，见 AGENTS.md）。

## 构建

```bash
make build      # 产出 bin/freepool 与 bin/mockupstream
```

二进制名是 `freepool`（CLI 命令同名）。`Makefile` 用 `-ldflags "-X llm-freepool/internal/buildinfo.Version=$(VERSION)"`
把版本号戳进二进制；VERSION 默认取 `git describe --tags --always --dirty`，可覆盖。

控制台：

```bash
make web       # 编入 internal/web/dist（需要 Node）
make force-web # 强制重建控制台
```

Go-only 改动不会触发 Vite 重建（Makefile 按控制台源变化判断）；改前端后先 `make web`。

## 测试与验收

```bash
make fmt       # gofmt -l -w .
make vet       # go vet
make test      # 单元测试（前先 check-scripts 校验 shell 脚本）
make race      # 单元测试（-race）
make check-scripts   # 校验所有 shell 脚本有 shebang 且 bash -n 通过
make test-accounts   # deploy/verify.sh 里的 T15 账户检查
```

端到端（本地 mock 中转站，零上游配额）：

```bash
make demo       # 端到端：抓取→探测→池→路由→流式→故障转移→重启恢复（13 步）
make acceptance # AT-1~AT-16、AT-19 验收套件（退出码=失败数）
make loadtest   # NFR-1 压测：直连基线 vs 经网关
make sdk-smoke  # 先 make serve；官方 openai + anthropic + responses SDK 冒烟
```

验收/压测/冒烟都自带 mock relay，不消耗上游配额。改动请求路径后请复核 `make loadtest`（NFR-1）。
改路由/协议/鉴权后请复核 `make acceptance`。

启动前配置预检（不启动、不改任何文件）：

```bash
make check-config
```

## 控制台开发

```bash
make web-dev   # 拉起网关与 Vite 开发服务器（state 走临时目录，不耗上游额度）
```

`web/src/gateway-access.json` 是能力声明的唯一来源：Vue 运行时与 Go 的 `internal/admin`
测试都读同一份。`internal/web/frontend_invariants_test.go` 守住五条"会静默坏掉"的前端结构
（未 import 的组件、scoped 样式漏 token、旧 toast 签名、getElementById 指向不存在的 id、
原生表单控件缺 `:id`）。改组件或模板前先看这份测试。

## 版本与发布

- 版本号来自 git 标签（`VERSION ?= $(shell git describe --tags --always --dirty ...)`）。
- 发布流程（跨编译 + systemd + 验证）见 [`DEPLOY.md`](DEPLOY.md)。
- `deploy/install.sh` 是幂等的：重跑会升级二进制、重启单元，不覆盖已有密钥。
