# Repository Guidelines

Always respond in 中文。

## Project Declaration

risk-tier: internal
observability: ci

- spec 文档目录：`docs/designs/`
- ADR 目录：`docs/adr/`（首条决策落地时创建）
- 设计权威版本：`docs/designs/agent-remote-use.md`

## 项目定位

agent-remote-use 是 tailnet 内的薄网关，让多个 Agent 安全共用多台真实设备（Windows、Mac，以后还有手机）。只做认证、租约、转发、文件、审计五件事；computer use 和 browser use 走上游开源工具，通过适配器接入，不自创统一动作。

暂定命令名 `aru`，同一个 Go 程序有网关、节点、客户端三种运行模式。

## Project Structure & Module Organization

仓库目前只有文档，还没有代码。

- `docs/designs/`：设计文档。
- `docs/ref/`：调研材料，只作参考，不是契约。
- `.github/workflows/`：gate-hub 生成的门禁调用方，不手改，变更走 gate-hub。

代码结构已定为 8 个包：`gateway`、`node`、`client`、`lease`、`adapter/desktop`、`adapter/webbridge`、`adapter/exec`、`proto`。

- `lease` 是纯逻辑状态机，不依赖网络，时钟可注入。
- 适配器的声明数据（动作、能力、文件字段、审计规则）是纯数据，网关和节点都用；调用和清理代码只有节点用。
- CLI 和 MCP 共用 `client` 包的操作表，不各写一份。
- 错误码只定义在 `proto`。

## Build, Test, and Development Commands

暂无。第一个 Go 增量建立 `go.mod` 和 `Makefile` 时，在这里写入实际命令；门禁按 `make lint`、`make test` 发现检查项。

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
