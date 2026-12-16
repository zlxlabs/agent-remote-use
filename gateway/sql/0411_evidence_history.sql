ALTER TABLE files ADD COLUMN content_deleted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE leases ADD COLUMN device_removed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE leases ADD COLUMN removed_holder_authorized INTEGER NOT NULL DEFAULT 0;
-- 同秒已结束租约无法区分同名重登记，保守地只允许管理员读取。
UPDATE leases SET device_removed = 1 WHERE NOT EXISTS (SELECT 1 FROM devices WHERE devices.name = leases.device AND (devices.created_at < leases.created_at OR leases.released_at IS NULL));
