CREATE TABLE reclaim_self_heal_audit (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  device TEXT NOT NULL,
  lease_id TEXT NOT NULL,
  resource TEXT NOT NULL,
  original_reason TEXT NOT NULL,
  healed_at INTEGER NOT NULL
);
