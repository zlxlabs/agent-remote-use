# A3-lease-tail 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `12143bd`。已整读设计「### 租约」续期段、`## Success Criteria`、骨架接缝。先落 `ARU_LEASE` 作为操作表 `--lease` 默认值（CLI `RunCLI` 与 MCP `coerceArgs` 共用 `fillEnvDefaults`）；extend/renew 不改写基准 TTL 需改 `lease.Renew`，已 scope-request seq=1。
- 关键决策与已否决方案：否决给 Param 加 Env 字段——第二个消费者说得出（CLI/MCP），但本卡只有 `ARU_LEASE` 一处，专用函数更小。轴表可疑点：Scope-Globs 未列 `lease/lease.go`，而 PR #6 主审点名的改写就在 `Renew` 的 `out.TTL = ttl`；不得按格只在网关补丁，否则纯函数仍把短 ttl 写进基准。
- 下一步唯一动作：提交 ARU_LEASE 单元并等 seq=1。

## 2026-11-05 extend/renew 不改写基准 TTL

- 当前阶段：implementing
- 本段结论：scope seq=1 批准。`lease.Renew` 不再赋值 `out.TTL`；`updateLeaseTimes`/`extendLease` 只写 `expires_at`。HTTP 与真实 CLI 断言短 ttl extend 之后调用续期仍按租约自身 TTL。
- 关键决策与已否决方案：否决只在网关 handler 里把 TTL 改回去——规则应留在 lease 纯函数。落库也不再写 ttl_seconds，避免内存与 DB 分叉。
- 下一步唯一动作：跑相关测试并提交。
