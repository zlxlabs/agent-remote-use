# Repository Guidelines

Always respond in 中文。

## Project Declaration

risk-tier: internal
observability: ci
verify-remote: gate.yml
verify-remote-main: main-verify.yml
verify-remote-evidence: main-verify.yml / verify :: MAIN-VERIFY-TESTED-EVIDENCE-V1 sha=(?P<sha>[0-9a-f]{40}) suite=make-test

- spec 文档目录：`docs/designs/`
- ADR 目录：`docs/adr/`（首条决策落地时创建）
- 设计权威版本：`docs/designs/agent-remote-use.md`

## 项目定位

agent-remote-use 是 tailnet 内的薄网关，让多个 Agent 安全共用多台真实设备（Windows、Mac，以后还有手机）。只做认证、租约、转发、文件、审计五件事；computer use 和 browser use 走上游开源工具，通过适配器接入，不自创统一动作。

暂定命令名 `aru`，同一个 Go 程序有网关、节点、客户端三种运行模式。

## Project Structure & Module Organization

- `cmd/aru`：同一二进制的入口（gateway / node / client 三种运行模式）。
- `proto`：协议、错误码、适配器声明类型。
- `gateway`：HTTP 与 WebSocket 网关；`gateway/sql/` 有序迁移（骨架 0001-0099）。
- `node`：节点与调用流水线（authorize / prepare / invoke / finish 各一文件）。
- `client`：HTTP 客户端与操作表；CLI 从表生成命令。
- `lease`：纯逻辑，不依赖网络和 SQLite，时钟可注入。
- `adapter/echo`：回显适配器；声明在 `adapter/echo/decl`，执行代码只给节点用。加适配器只需新增 `adapter/<名>/`（含 `decl` 声明子包）、`gateway/decl_<名>.go`、`node/adapter_<名>.go`（`init` 注册）——节点侧经 `node/adapter_registry.go` 的 `registerAdapterAttacher` 在 `New` 时挂载（适配器生命周期 Start/Close、租约观察者），会话类资源另经 `node/session_binder.go` 的 `registerSessionBinder` 绑定租约会话（如 WebBridge 的 session 字段）；不要改 `gateway.go` / `node.go` 的适配器列表。
- `docs/designs/`：设计文档。
- `docs/ref/`：调研材料，只作参考，不是契约。
- `gate.yml` 由 gate-hub 生成不手改；`main-verify.yml` 为本仓自有。

`adapter/desktop`（agent-desktop 适配器）、`adapter/webbridge`（浏览器 profile）、`adapter/exec`（进程执行）均已建立。

- `lease` 是纯逻辑状态机，不依赖网络，时钟可注入。
- 适配器的声明数据（动作、能力、文件字段、审计规则）是纯数据，网关和节点都用；调用和清理代码只有节点用。
- CLI 和 MCP 共用 `client` 包的操作表，不各写一份。
- 错误码只定义在 `proto`。

## Build, Test, and Development Commands

本机和 CI 都没有可用的 `go` 在 PATH 上，工具链走 Docker 镜像 `golang:1.25`。

- `make lint`：`gofmt` 无差异、`go vet ./...`、`CGO_ENABLED=0` 下交叉编译 `windows/amd64`、`darwin/arm64`、`linux/amd64`，并检查 `go list -deps ./gateway` 不得依赖 `adapter/` 下非 `/decl` 包。
- `make test`：`go test -race ./...`（仅测试开 cgo；构建产物始终 `CGO_ENABLED=0`）。
- `make dist VERSION=0.1.0`：经 Docker 交叉构建六个平台单文件并生成 `dist/SHA256SUMS`；版本必须是合法版本号。

## Coding Style & Naming Conventions

- Go 标准格式，`CGO_ENABLED=0`，保持一条命令交叉编译。
- SQLite 用 `modernc.org/sqlite`，WebSocket 用 `github.com/coder/websocket`，新增依赖要说得出理由。
- 不做 fallback、自动重试和防御式 try-catch，错误 fail fast 上抛。调用语义是至多一次，绝不自动重发。
- 领域词统一用 `lease`（租约）、`holder`（持有者）、`device`、`resource`、`reclaim`（回收）、`quarantined`（隔离）。
- 禁用裸角色文件名：`utils`、`helpers`、`types`、`common`。
- 错误码用全大写字面量（如 `LEASE_EXPIRED`），日志每行带 `call_id`、`lease_id`、`device`，工具参数不进日志。
- 测试文件与源文件同目录，命名 `<源文件>_test.go`。

## Testing Guidelines

- 用 Go 自带的 `go test`，优先表驱动。
- 第一条测试穿过真实入口，用回显适配器走通申请、调用、归还。
- 每个新测试都要说得出改坏哪处会红。
- 跨边界测试断言节点实际发给上游的 argv 和 HTTP 请求体，不只测内部结构体。
- 假上游的请求和响应形状必须来自真实上游的录制或 `--help`，遇到未声明的选项或形状直接失败。新增工具或升级上游版本时先核对真实形状。
- 主干推送由 `main-verify.yml` 全量验证，红了按主干红处理。
- 时序用可注入时钟和可控暂停点，不靠 sleep。
- 需要真实桌面的验证走手工清单：macOS 权限必须在 LaunchAgent 下测，SSH 下的结果不算；Windows 必须在交互会话测，Session 0 下列表为空是假成功。

验收反例见设计文档的 Success Criteria。

## Commit & PR Guidelines

- 走 PR，不直接写 `main`。一增量一 PR，合并后主干可用。
- 分支名 `feat/*`、`fix/*`、`chore/*`、`docs/*`；commit message 用约定式前缀。
- 合并前 CI 和 gate 全绿；draft PR 的绿不算主审通过。

## Security & Configuration Tips

- 仓库将来计划开源，代码和文档里不写 tailnet 地址、令牌、内部主机信息。开源前要重新审查 `docs/designs/` 和 `docs/ref/`。
- `.env*` 不进仓库。
- 上游工具只听 127.0.0.1，节点主动连网关，不开放设备端口。
- 令牌只存哈希。审计默认只存参数的 HMAC，适配器声明可明文记录的字段。
- 设备实测时，公司机器的屏幕和页面内容不回显，只输出状态和数量；不碰用户已打开的标签页和会话。
