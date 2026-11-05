CREATE TABLE files (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  name TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  size INTEGER NOT NULL,
  executable INTEGER NOT NULL DEFAULT 0,
  device TEXT NOT NULL DEFAULT '',
  resource TEXT NOT NULL DEFAULT '',
  lease_id TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT 'input',
  created_at INTEGER NOT NULL,
  expire_at INTEGER NOT NULL
);
CREATE INDEX files_expire ON files(expire_at);
