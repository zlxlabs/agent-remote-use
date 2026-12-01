-- Existing rows have no authenticated boot generation and cannot prove self-heal.
ALTER TABLE reclaim_stuck_calls ADD COLUMN boot_id TEXT NOT NULL DEFAULT '';
ALTER TABLE resource_states ADD COLUMN reclaim_boot_id TEXT NOT NULL DEFAULT '';
