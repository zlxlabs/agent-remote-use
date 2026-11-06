# R5 WebBridge 健康探测修复进度

## 2026-11-06 上游健康接口对齐

- 当前阶段：implementing（代码与本地验证完成，待提交推送）
- 本段结论：保留 `6d89161` 的 Windows 家目录隔离修复，并将默认探测改为 `GET /status`，仅在 `extension_connected=true` 时判健康；适配器假进程与真实 aru E2E 假上游均已同步。新探测测试先按断言失败（旧路径返回 HTTP 404）转红，`make lint test` 与 `go test -race -count=1 ./...` 现已通过。
- 关键决策与已否决方案：以真机观测到的 `/status` 和 `extension_connected` 字段为准；保留原 1024 字节响应上限，不保留 `/health` 兼容路由或 `extension=ready` 判据。
- 下一步唯一动作：末次 scope 检查后提交本修复并向既有 PR 分支推送一次。
