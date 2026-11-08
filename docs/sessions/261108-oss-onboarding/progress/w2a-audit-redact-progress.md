# w2a-audit-redact 进度

## 2026-11-09 开工

- 当前阶段：implementing
- 本段结论：现场干净，HEAD 即卡面 Base `715585a`。把 `AuditHMACFields` 黑名单改成 `AuditPlainFields` 白名单；未列入的顶层字段一律 HMAC，嵌套对象不递归。
- 关键决策与已否决方案：字段名用 `AuditPlainFields`，删除旧字段不留别名。exec `secrets` 仍按 map 逐值打码，不把整个对象收成一条 HMAC。非对象 params 改为 `BAD_REQUEST` fail fast，不再原样落库。
- 下一步唯一动作：改 proto、`auditParams`、各适配器白名单和测试。

## 2026-11-09 实现与单测

- 当前阶段：implementing
- 本段结论：`AuditPlainFields` 白名单已落到 proto 与全部适配器声明。`auditParams` 对未列入的顶层字段做 HMAC，嵌套对象整字段处理。`TestE2EAuditRedactsEchoParams` 经真实 CLI 断言 SQLite `calls.params` 与证据 tar 中 evidence.json 都不含 `SYNTHETIC_AUDIT_SECRET`。scope seq=1 已批 `adapter/cua/cua_test.go`。
- 关键决策与已否决方案：WebBridge 除 navigate.url / upload.files 外空白名单（schema 未声明字段名，不发明键）。echo 按卡面不声明白名单。按键名（keys/key/modifiers）不进白名单。
- 下一步唯一动作：提交、写报告、scope 自检、开 draft PR。
