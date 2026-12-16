ALTER TABLE files ADD COLUMN content_deleted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE leases ADD COLUMN removed_device_id TEXT NOT NULL DEFAULT '';
ALTER TABLE leases ADD COLUMN removed_holder_authorized INTEGER NOT NULL DEFAULT 0;
-- 无法辨认代际的旧租约统一归入 legacy；同秒已结束的租约只允许管理员读取。
UPDATE leases SET removed_device_id = 'legacy' WHERE NOT EXISTS (SELECT 1 FROM devices WHERE devices.name = leases.device AND (devices.created_at < leases.created_at OR leases.released_at IS NULL));
