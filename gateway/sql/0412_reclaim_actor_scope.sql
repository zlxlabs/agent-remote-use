ALTER TABLE resource_states ADD COLUMN actor_possible INTEGER NOT NULL DEFAULT 1 CHECK (actor_possible IN (0, 1));
ALTER TABLE lease_resources ADD COLUMN reclaim_boot_id TEXT NOT NULL DEFAULT '';
