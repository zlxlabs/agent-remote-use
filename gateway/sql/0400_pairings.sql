CREATE TABLE pairings (
  id TEXT PRIMARY KEY,
  secret_hash TEXT,
  grant_token_id TEXT NOT NULL,
  state TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  approve_deadline INTEGER,
  failures INTEGER NOT NULL DEFAULT 0,
  session_key_hash TEXT,
  device_name TEXT,
  platform TEXT,
  offered_resources TEXT,
  approved_resources TEXT,
  device TEXT,
  node_token_id TEXT
);

CREATE INDEX pairings_state ON pairings(state);
