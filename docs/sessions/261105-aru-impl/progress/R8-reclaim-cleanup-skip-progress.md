# R8 回收资源丢失进度

## 2026-11-06 修复与跨边界回归

- 当前阶段：implementing
- 本段结论：WSReclaim 增加完整资源快照并由网关下发；节点在本地租约已被 release 删除后仍执行适配器清理，缺少全量资源快照时隔离。节点、网关归还/到期/重连测试通过；真实 aru 网关与节点进程加 testdata/fake_webbridge 的归还测试确认 capture 中出现对应 session 的 close_session。
- 关键决策与已否决方案：保持 applyLease 的 release 语义和推送顺序不变，Resources 仍以 nil 表示全量；回收只从 LeaseResources 取全量资源，不以本地租约表作回退。reclaimLeaseResources 同时被普通派发和重连对账消费，保留该小函数避免两处资源快照语义分叉。
- 下一步唯一动作：运行 `make lint test` 全量验证。
