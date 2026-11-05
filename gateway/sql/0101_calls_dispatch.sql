ALTER TABLE calls ADD COLUMN dispatch_id TEXT NOT NULL DEFAULT '';

CREATE INDEX calls_dispatch ON calls(dispatch_id);
