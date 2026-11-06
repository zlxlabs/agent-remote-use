# R6 WebBridge start liveness progress

## 2026-11-06 协议实测修复

- 当前阶段：implementing（实现与全量验证完成，提交后待最小红验及推送）
- 本段结论：WebBridge 请求已按 `action`/`args`/`session` 发出，真实响应 envelope 中 `ok:false` 或缺少 `ok` 均失败；动作声明、文件输出和真实形状假上游已覆盖。`make lint test` 与 `go test -race -count=1 ./...` 均通过。
- 关键决策与已否决方案：保留 `ok:true` 的完整响应供节点 `finish` 处理 `data.path`；上游失败统一返回 `INTERNAL`，错误文本带上游 code 并将 message 截断到 256 个 Unicode 字符；不把上游错误内容写入日志，不自动重试。
- 下一步唯一动作：提交后做最小注入断言红验，恢复并复验，再按卡面只推送一次。
