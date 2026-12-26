package gateway

import (
	"database/sql"
	"io/fs"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestMigration0410SettlesOnlyReleasedOccupancies(t *testing.T) {
	t.Parallel()
	db := occupancyDB(t, t.TempDir())
	seed0406Baseline(t, db)
	paths, err := fs.Glob(sqlFS, "sql/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if path < "sql/0407_" || path >= "sql/0410_" {
			continue
		}
		body, err := sqlFS.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := execScript(tx, string(body)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations VALUES (?, 1)`, strings.TrimSuffix(baseName(path), ".sql")); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO reclaim_stuck_calls(lease_id, dispatch_id, resource, tool, started_at, boot_id) VALUES
		('l_0409_active', 'd_active', 'echo', 'echo', 1, 'boot'),
		('l_0409_ended', 'd_released', 'fs', 'fs', 1, 'boot'),
		('l_missing', 'd_missing', 'echo', 'echo', 1, 'boot')`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id      string
		settled bool
	}{{"d_active", false}, {"d_released", true}, {"d_missing", false}} {
		var settled, released sql.NullInt64
		if err := db.QueryRow(`SELECT s.settled_at, r.released_at FROM reclaim_stuck_calls s LEFT JOIN lease_resources r ON r.lease_id=s.lease_id AND r.resource=s.resource WHERE s.dispatch_id=?`, tc.id).Scan(&settled, &released); err != nil {
			t.Fatal(err)
		}
		if settled.Valid != tc.settled || tc.settled && (!released.Valid || settled.Int64 != released.Int64) {
			t.Fatalf("%s settled=%v released=%v", tc.id, settled, released)
		}
	}
}

func TestFinishResourceOccupancyRollsBackIfSettlementFails(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	owner := h.createAgent(t, "mac1:echo")
	id := leaseRawID(pendingLease(t, h, owner, "echo", "release", "rcl_atomic"))
	if err := h.g.saveReclaimStuckCallsLocked(id, "boot", []proto.ReclaimStuckCall{{DispatchID: "d_atomic", Resource: "echo", Tool: "echo"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`CREATE TRIGGER fail_settlement BEFORE UPDATE OF settled_at ON reclaim_stuck_calls BEGIN SELECT RAISE(ABORT, 'settlement failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := finishResourceOccupancy(h.g.db, id, "mac1", "echo", 100); err == nil {
		t.Fatal("expected settlement failure")
	}
	var released, settled sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT r.released_at, s.settled_at FROM lease_resources r JOIN reclaim_stuck_calls s ON s.lease_id=r.lease_id AND s.resource=r.resource WHERE r.lease_id=?`, id).Scan(&released, &settled); err != nil {
		t.Fatal(err)
	}
	if released.Valid || settled.Valid {
		t.Fatalf("failed settlement was not atomic: released=%v settled=%v", released, settled)
	}
}
