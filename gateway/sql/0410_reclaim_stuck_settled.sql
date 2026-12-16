ALTER TABLE reclaim_stuck_calls ADD COLUMN settled_at INTEGER;

UPDATE reclaim_stuck_calls
SET settled_at = (SELECT r.released_at FROM lease_resources r
                  WHERE r.lease_id = reclaim_stuck_calls.lease_id
                    AND r.resource = reclaim_stuck_calls.resource)
WHERE EXISTS (SELECT 1 FROM lease_resources r
              WHERE r.lease_id = reclaim_stuck_calls.lease_id
                AND r.resource = reclaim_stuck_calls.resource
                AND r.released_at IS NOT NULL);
