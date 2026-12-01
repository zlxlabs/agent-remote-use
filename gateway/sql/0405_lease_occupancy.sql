ALTER TABLE lease_resources ADD COLUMN holder_released_at INTEGER;
ALTER TABLE lease_resources ADD COLUMN reclaim_reason TEXT NOT NULL DEFAULT '';

-- 历史已释放行不再属于持有者。旧整租两次提交都成功时，父租约仍有 pending，
-- 这些资源必须重新占用，直到清理证实成功。较早已部分归还的行不复活。
-- 若旧竞态已产生另一个活跃持有者，保留原唯一索引，升级失败而非任选一方放行。
-- 旧版本只提交 released_at 就崩溃的行没有 pending，无法和正常清理过的行区分。
UPDATE lease_resources SET holder_released_at = released_at WHERE released_at IS NOT NULL;

UPDATE lease_resources AS r
SET holder_released_at = COALESCE(r.holder_released_at, l.reclaim_pending_at),
    released_at = NULL
FROM leases AS l
WHERE r.lease_id = l.id AND l.reclaim_pending_at IS NOT NULL
  AND (r.released_at IS NULL OR r.released_at = l.released_at OR r.released_at >= l.reclaim_pending_at);
