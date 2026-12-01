-- 活跃租约尚无结束原因。历史已结束行的原因不可从回收状态推断。
ALTER TABLE leases ADD COLUMN end_reason TEXT NOT NULL DEFAULT '';
UPDATE leases SET end_reason = 'unknown' WHERE released_at IS NOT NULL;

-- fs 是共享的伴随资源。保留每个租约各自的资源行，但不纳入设备级唯一占用。
DROP INDEX lease_resources_active;
CREATE UNIQUE INDEX lease_resources_active ON lease_resources(device, resource)
  WHERE released_at IS NULL AND resource <> 'fs';
