CREATE TABLE resource_readiness (
  device TEXT NOT NULL,
  resource TEXT NOT NULL,
  boot_id TEXT NOT NULL,
  ready INTEGER NOT NULL CHECK (ready IN (0, 1)),
  reason TEXT NOT NULL,
  since INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (device, resource)
);

INSERT INTO resource_readiness(device, resource, boot_id, ready, reason, since, updated_at)
  SELECT s.device, s.resource, COALESCE(d.boot_id, ''), 0, s.reason, s.since, s.updated_at
  FROM resource_states s LEFT JOIN devices d ON d.name = s.device
  WHERE s.state = 'tool_unavailable' AND s.detail = 'boot_readiness';

DELETE FROM resource_states WHERE state = 'tool_unavailable' AND detail = 'boot_readiness';
