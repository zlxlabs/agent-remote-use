CREATE TABLE lease_resources (
  lease_id TEXT NOT NULL REFERENCES leases(id) ON DELETE CASCADE,
  device TEXT NOT NULL,
  resource TEXT NOT NULL,
  released_at INTEGER,
  PRIMARY KEY (lease_id, resource)
);

INSERT INTO lease_resources(lease_id, device, resource, released_at)
  SELECT id, device, resource, released_at FROM leases;

DROP INDEX IF EXISTS leases_active;
ALTER TABLE leases DROP COLUMN resource;

ALTER TABLE leases ADD COLUMN reclaim_pending_at INTEGER;
ALTER TABLE leases ADD COLUMN reclaim_reason TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX lease_resources_active ON lease_resources(device, resource) WHERE released_at IS NULL;

CREATE TABLE resource_states (
  device TEXT NOT NULL,
  resource TEXT NOT NULL,
  state TEXT NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (device, resource)
);

CREATE TABLE gateway_state (
  key TEXT PRIMARY KEY,
  value INTEGER NOT NULL
);
