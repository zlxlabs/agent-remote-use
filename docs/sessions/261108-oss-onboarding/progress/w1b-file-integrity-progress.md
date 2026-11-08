# w1b-file-integrity 进度

## 2026-11-08 实现与测试

- 当前阶段：implementing
- 本段结论：证据导出写 200 前打开全部产物，缺失返回 EVIDENCE_INCOMPLETE；CLI 解包按清单核成员与哈希；MCP file_get 与 CLI 共用 SHA-256 和长度校验。gateway/client 相关测试已绿。
- 关键决策与已否决方案：不做残缺 tar 成功（否决 continue+日志）；不缓冲整包；verifyFileIntegrity 仅服务 CLI 与 MCP 两个消费者。proto/errors.go 已获批 seq=1。
- 下一步唯一动作：提交、推送并开 draft PR。
