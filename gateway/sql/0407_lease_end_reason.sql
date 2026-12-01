-- 活跃租约尚无结束原因。历史已结束行的原因不可从回收状态推断。
ALTER TABLE leases ADD COLUMN end_reason TEXT NOT NULL DEFAULT '';
UPDATE leases SET end_reason = 'unknown' WHERE released_at IS NOT NULL;
