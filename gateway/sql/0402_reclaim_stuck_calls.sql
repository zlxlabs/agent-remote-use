CREATE TABLE reclaim_stuck_calls (
  lease_id TEXT NOT NULL,
  dispatch_id TEXT NOT NULL,
  resource TEXT NOT NULL,
  tool TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  PRIMARY KEY (lease_id, dispatch_id)
);
