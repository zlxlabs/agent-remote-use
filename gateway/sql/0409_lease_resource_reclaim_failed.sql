-- 伴随资源（fs）的回收失败终态落在租约级：lease_resources 自身。设备级
-- resource_states 的主键是 (device, resource)，共享的 fs 不能写成设备级
-- quarantined 阻塞其他正常租约。reclaim_failed_at 非空即回收终态：
-- prepareReclaimLocked 与 pendingReclaimLeases 跳过该行（终止重发循环），
-- clearCompletedReclaim 视为已收敛；占用（released_at IS NULL）保留到
-- admin clear 重清验证通过（finishResourceOccupancy 解除并清空两列）。
ALTER TABLE lease_resources ADD COLUMN reclaim_failed_at INTEGER;
ALTER TABLE lease_resources ADD COLUMN reclaim_error TEXT NOT NULL DEFAULT '';
