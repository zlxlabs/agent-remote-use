# S-skeleton 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `9f31b05`，按设计 Recommended Approach 到安装方式、Success Criteria、Worktree parallelization strategy 整读后开工。先落 go.mod / Makefile / proto / lease。
- 关键决策与已否决方案：lease 用纯函数（`Acquire`/`Release` 吃当前活跃列表）而不是内存 Machine 双写 SQLite，避免两份状态；时钟以 `time.Time` 参数注入。否决宿主装 go。
- 下一步唯一动作：写入 go.mod、Makefile、proto、lease 并跑通 `make test`。

## 2026-11-05 骨架可测

- 当前阶段：implementing
- 本段结论：六处接缝已落地（decl 分层、node 流水线、路由注册表、迁移编号段、client 操作表、纯 lease）。`make lint` 与 `make test` 退出码 0。端到端走真实 `aru` 二进制申请、回显调用、归还。
- 关键决策与已否决方案：sqlite 钉在 `modernc.org/sqlite v1.59.0`（v1.60+ 要 go 1.26，镜像是 1.25）。lease 纯函数吃活跃列表，不双写内存机。节点重连是卡面要求，不是调用重发。否决给 listen/data-dir 设默认值。
- 下一步唯一动作：小步提交并做 CALL_ID_CONFLICT 红验、e2e/重连 -race 连跑 5 次。

## 2026-11-05 红验与连跑

- 当前阶段：implementing
- 本段结论：CALL_ID_CONFLICT 红验转红为 `POST /v1/calls status=200 want=409`（断言对比，非编译错误）。声明分层检查在网关 import `adapter/echo` 时打印该包并退出 1。e2e 与重连 -race count=5 全 PASS。
- 关键决策与已否决方案：红验只改 `existing.ParamsHash != ph` 那一行谓词为 `false && ...`，还原同一行，不用 checkout 整文件。
- 下一步唯一动作：提交 AGENTS/README，跑 scope check，写报告并 push。

## 2026-11-05 路由自挂

- 当前阶段：implementing
- 本段结论：网关路由改为各域文件 `init` 里 `registerRoutes`，后续线加 `routes_*.go` 不必改 `routes.go` 的列表。回归测试通过。
- 关键决策与已否决方案：否决保留 `allRoutes` 里手写 append——那会让并行线挤在同一处。
- 下一步唯一动作：提交本改动、写报告。

## 2026-11-05 F1 下发 ID

- 当前阶段：implementing
- 本段结论：等待表改按网关生成的 dispatch_id 索引；用户 call_id 仍进日志。两令牌同 call_id 并发各拿各的结果。
- 关键决策与已否决方案：否决继续用 call_id 当 WS 关联键。节点同步 invoke，用 watch 暂停点保证两调用都进等待表。
- 下一步唯一动作：红验 deliver 改回 CallID 后提交 F1。

## 2026-11-05 修复轮
- 当前阶段：implementing
- 本段结论：F1 下发 ID、F2 锁外写、F3 GOFLAGS、F4 错误码与适配器 init 注册。
- 关键决策与已否决方案：CallUnknown=RESULT_UNKNOWN。写失败不回滚。
- 下一步唯一动作：make lint test，push。

## 2026-11-05 F5 调用不阻塞读循环

- 当前阶段：implementing
- 本段结论：call 进独立 goroutine；lease_update 仍在读循环按到达顺序应用。写失败只记日志。
- 关键决策与已否决方案：会话结束不等待在途调用。结果写用连接级 mutex，闭包抓住本段 conn，避免写到新会话。
- 下一步唯一动作：红验去掉 go 后提交。
