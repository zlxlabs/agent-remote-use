# M1-mcp 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：基线 `cbbae341bf960710a18bc36f4057eca58e3a2bbc`，worktree 干净。整读 Agent 入口、Success Criteria、骨架六处接缝后开工。当前操作表只有 lease/call/status/admin，未落地的入口工具不造 stub。
- 关键决策与已否决方案：MCP 自行实现 stdio JSON-RPC（NDJSON），不引入官方 SDK。`aru mcp` 注册进 client 操作表走现有 `RunCLI`，不改 `cmd/aru/main.go`（卡面 Scope 未授权该文件；写 `cmd/aru/mcp.go` 的 `runMCP` 会因未被调用而编译失败）。工具名 `call`→`device_call`、`status`→`device_status`，其余 `Name` 的 `.` 换成 `_`。表里的 admin 操作一并暴露（非目标：表里有什么就暴露什么）。否决为未落地操作手写固定工具列表。
- 下一步唯一动作：写入 `client/mcp.go` 与枚举/非法参数测试，跑通 `go test ./client`。

## 2026-11-05 stdio JSON-RPC 与枚举测试

- 当前阶段：implementing
- 本段结论：`client/mcp.go` 实现最小 NDJSON JSON-RPC（initialize / tools/list / tools/call）。工具从操作表生成；`call`/`status` 映射为设计名 `device_call`/`device_status`。缺参数、未知参数、未知工具返回 `MCP_INVALID_PARAMS`。`go test -race ./client` 通过。
- 关键决策与已否决方案：`mcp` 本身是运行模式，从工具列表排除。参数 schema 取自 `Op.Params`（适配器声明尚无字段 schema，device_tools 未进表）。非法参数走 JSON-RPC -32602，工具执行失败走 `isError` 文本，不混成一种错误。
- 下一步唯一动作：写 `cmd/aru/mcp_e2e_test.go`，真实子进程走通申请、回显调用、归还。

## 2026-11-05 真实子进程 stdio e2e

- 当前阶段：implementing
- 本段结论：`cmd/aru/mcp_e2e_test.go` 以真实 `aru mcp` 进程经 stdio 完成 initialize、tools/list、lease_acquire、回显 device_call、lease_release。跨边界断言节点 `echo-invocations.jsonl` 含实际上游 params 字节。`go test -race ./cmd/aru` 通过。
- 关键决策与已否决方案：无。复用同包 e2e 的 `aruBin`/`startAndWait`，不另起 TestMain。
- 下一步唯一动作：跑 `make lint test`，再做枚举与 MCP_INVALID_PARAMS 红验。

## 2026-11-05 红验与收口

- 当前阶段：implementing
- 本段结论：三条红验均为断言失败后还原：`mcpTools` 漏 `call` 时 `mcp tools=8 ops=9`；`invalidParams` 改 `BAD_REQUEST` 时 `data.code=BAD_REQUEST want=MCP_INVALID_PARAMS`；`call` 映射改回 `call` 时 `missing device_call`。已压到预算内。
- 关键决策与已否决方案：红验只改刚注入的那一行，不用 `git checkout --`。否决为压行数删掉枚举或非法参数测试。
- 下一步唯一动作：`make lint test`、scope check、写报告并 push。

## 2026-11-05 修复：Agent 入口固定 13 工具

- 当前阶段：implementing
- 本段结论：`tools/list` 只暴露设计 13 名中、操作表已有对应项的工具。admin_* 与 `lease.get`/`mcp` 走 CLI 专属名单。调用 `admin_token_create` 返回 `MCP_INVALID_PARAMS`。枚举测试锁死「暴露项⊆固定表」且「每个操作要么进固定表要么进 CLI 专属」。
- 关键决策与已否决方案：否决继续按操作表全量暴露。CLI 专属名单显式列出当前 admin 操作，新增未登记操作会红。
- 下一步唯一动作：提交本修复，把 `admin_token_create` 注入固定表做红验后还原，跑 `make lint test` 并 push。

## 2026-11-05 修复红验

- 当前阶段：implementing
- 本段结论：把固定表中 `evidence_export` 换成 `admin_token_create` 后 `TestMCPToolsMatchOpsTable` 转红为 `tools/list contains admin tool admin_token_create`（断言失败）。已按行还原。
- 关键决策与已否决方案：红验改固定表一行，不用 `git checkout --`。
- 下一步唯一动作：`make lint test` 后 push，不开 PR。
