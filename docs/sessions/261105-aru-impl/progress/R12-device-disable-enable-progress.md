# R12 device disable/enable 进度

## 2026-11-06 行政禁用与恢复

- 当前阶段：implementing
- 本段结论：管理 CLI、网关路由与设备状态持久覆盖已实现；节点状态上报、重连和网关重启不清除 disabled。真实 CLI/网关/节点端到端、`make lint test` 与 `go test -race -count=1 ./...` 均通过。
- 关键决策与已否决方案：以 `disabled` 标志叠加 `reported_status` 保存节点实际状态，不关 WebSocket、不回收现有租约；新调用在网关派发前拒绝。因卡面漏列必要接缝，`gateway/call.go` scope seq 1、`client/mcp_test.go` scope seq 2 已获批。
- 下一步唯一动作：运行 scope check、完成报告契约检查并提交推送。
