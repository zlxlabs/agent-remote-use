# w1c-retention 进度

## 2026-11-08 开工

- 当前阶段：implementing
- 本段结论：过期文件走现有 sweeper 每拍调用 `cleanupExpiredFiles`；调用行按租约 `released_at + 7 天` 删除；`storageUsed` 排除 `expire_at` 已过的行。不新增独立清扫服务、不改 evidence、不加迁移。
- 关键决策与已否决方案：保留期用已有 `proto.TempFileRetention` / `ArtifactRetention` / `StorageCleanupPeriod`。否决给 Gateway 加 `lastRetentionSweep`（`gateway.go` 不在授权范围）。否决按 `created_at` 删调用（与「租约结束后 7 天」不符）。90 天审计无独立表，本卡不另删，写入报告。
- 下一步唯一动作：写 `retention_test.go` E2E（经 sweeper 循环，可注入时钟）并跑网关包测试。

## 2026-11-08 实现完成

- 当前阶段：implementing
- 本段结论：`sweepExpiredNow` 每拍调用 `retentionSweep`；调用行按 `released_at + ArtifactRetention` 删除；`storageUsed` 排除已过期行。E2E 经 `Open`→sweeper 循环、可注入时钟推进后断言磁盘与 DB 删除。`make lint` 与定向 `go test ./gateway` 已绿。
- 关键决策与已否决方案：清理密于设计 1h（复用 5s sweeper，不新增 Gateway 字段）。未归还租约的调用保留。`TestCleanupExpiredFiles` 仍直接调函数。90 天审计无独立表，不另删。
- 下一步唯一动作：提交、开 draft PR、写报告。

## 2026-11-08 续修：7 天清结果、90 天删行

- 当前阶段：implementing
- 本段结论：验收指出 7 天整行删除会丢掉审计。改为租约结束后 7 天只把 `result` 置 NULL，90 天（`AuditRetention`）再删整行。E2E 经 sweeper 推进到 8 天与 91 天。
- 关键决策与已否决方案：`proto` 不在范围内，常量写在 `gateway/retention.go`。7 天只清 `result`（结果投影 / result_file 展开的唯一列）；`error`/`params_hash`/`dispatch_id` 留作审计或身份。否决 7 天删整行。
- 下一步唯一动作：跑定向测试、提交并推同一 PR。
