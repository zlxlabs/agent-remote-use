CREATE TABLE tokens (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  hash TEXT NOT NULL UNIQUE,
  user_id TEXT NOT NULL DEFAULT '',
  device TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  revoked_at INTEGER
);

CREATE TABLE devices (
  name TEXT PRIMARY KEY,
  node_token_id TEXT NOT NULL,
  protocol_version TEXT NOT NULL DEFAULT '',
  boot_id TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  last_seen INTEGER,
  created_at INTEGER NOT NULL
);

CREATE TABLE leases (
  id TEXT PRIMARY KEY,
  device TEXT NOT NULL,
  resource TEXT NOT NULL,
  holder_token_id TEXT NOT NULL,
  ttl_seconds INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  released_at INTEGER
);

CREATE UNIQUE INDEX leases_active ON leases(device, resource) WHERE released_at IS NULL;

CREATE TABLE calls (
  token_id TEXT NOT NULL,
  call_id TEXT NOT NULL,
  params_hash TEXT NOT NULL,
  lease_id TEXT NOT NULL,
  device TEXT NOT NULL,
  resource TEXT NOT NULL,
  tool TEXT NOT NULL,
  params TEXT NOT NULL,
  status TEXT NOT NULL,
  result TEXT,
  error TEXT,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (token_id, call_id)
);
