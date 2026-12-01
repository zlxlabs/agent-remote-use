package gateway

import (
	"errors"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestMigration0405RejectsLegacyDoubleOccupation(t *testing.T) {
	dir := t.TempDir()
	db := occupancyDB(t, dir)
	first, _, _ := seedLegacyPendingOccupancy(t, db)
	// 0404 允许在旧租约待回收时授予其已标 released_at 的资源。
	old := &Gateway{db: db, clock: lease.SystemClock{}}
	_, token, err := newToken(proto.KindAgent, "second-holder", "")
	if err != nil {
		t.Fatal(err)
	}
	token.resources = []resourceGrant{{device: "mac1", resource: "echo"}}
	if err := old.insertToken(token); err != nil {
		t.Fatal(err)
	}
	const second = "l_legacy_second"
	if err := old.insertLease(lease.Acquire(old.clock.Now(), second, "mac1", token.id, []string{"echo"}, 0)); err != nil {
		t.Fatal(err)
	}
	g, err := Open(dir, old.clock)
	if g != nil {
		g.Close()
		t.Fatal("gateway must not start with double occupation")
	}
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 2067 || !strings.Contains(err.Error(), "0405_lease_occupancy") {
		t.Fatalf("startup must report 0405 unique-index collision, got %v", err)
	}
	var rolledBack bool
	if err := db.QueryRow(`SELECT
		NOT EXISTS(SELECT 1 FROM schema_migrations WHERE id >= '0405_') AND
		NOT EXISTS(SELECT 1 FROM pragma_table_info('lease_resources') WHERE name IN ('holder_released_at', 'reclaim_reason')) AND
		(SELECT released_at IS NOT NULL FROM lease_resources WHERE lease_id = ? AND resource = 'echo') AND
		(SELECT released_at IS NULL FROM lease_resources WHERE lease_id = ? AND resource = 'echo')`, first, second).Scan(&rolledBack); err != nil || !rolledBack {
		t.Fatalf("failed upgrade must roll back schema, migration ledger and both occupancy rows: ok=%v err=%v", rolledBack, err)
	}
}
