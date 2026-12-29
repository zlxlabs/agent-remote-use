package gateway

import (
	"database/sql"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestMigration0405RejectsLegacyDoubleOccupation(t *testing.T) {
	t.Parallel()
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

func seedMigrationsBefore(t *testing.T, db *sql.DB, cutoff string) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE schema_migrations (id TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	paths, err := fs.Glob(sqlFS, "sql/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if path >= cutoff {
			break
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
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations VALUES (?, 1)`, strings.TrimSuffix(baseName(path), ".sql")); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

// seed0406Baseline 应用 0001..0406 迁移，然后按 0406 schema 落库：
// 1 条活跃租约（echo+fs 在持）与 1 条已结束租约（fs，released_at 非空）。
func seed0406Baseline(t *testing.T, db *sql.DB) {
	t.Helper()
	seedMigrationsBefore(t, db, "sql/0407_")
	// 活跃租约的有效期相对真实时钟取未来值：Open 的 recoverLeases 会把
	// 已过期租约标记待回收并写 end_reason，不能让种子行在断言前被清扫。
	const ttl = int64(3600)
	now := time.Now().Unix()
	if _, err := db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at)
		VALUES ('l_0409_active', 'mac1', 'tok_a', 600, ?, ?)`, now, now+ttl); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO lease_resources(lease_id, device, resource) VALUES
		('l_0409_active', 'mac1', 'echo'), ('l_0409_active', 'mac1', 'fs')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at, released_at)
		VALUES ('l_0409_ended', 'mac1', 'tok_a', 600, ?, ?, ?)`, now-1200, now-600, now-600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO lease_resources(lease_id, device, resource, released_at)
		VALUES ('l_0409_ended', 'mac1', 'fs', ?)`, now-600); err != nil {
		t.Fatal(err)
	}
}

// 0406→最新（0407+0409）迁移直测（#449 E 组）：历史已结束租约补
// end_reason='unknown'、活跃租约为空串；同设备两条活跃租约可同时持有 fs，
// 独占资源仍被唯一索引拦截；lease_resources 具备 reclaim_failed_at（NULL）
// 与 reclaim_error（”）。
func TestMigrationThrough0409SeedsCompanionTerminalFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := occupancyDB(t, dir)
	seed0406Baseline(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	h := startGatewayAt(t, dir)
	var activeReason, endedReason string
	if err := h.g.db.QueryRow(`SELECT end_reason FROM leases WHERE id = 'l_0409_ended'`).Scan(&endedReason); err != nil {
		t.Fatal(err)
	}
	if err := h.g.db.QueryRow(`SELECT end_reason FROM leases WHERE id = 'l_0409_active'`).Scan(&activeReason); err != nil {
		t.Fatal(err)
	}
	if endedReason != "unknown" || activeReason != "" {
		t.Fatalf("end_reason after migration: ended=%q active=%q, want unknown/empty", endedReason, activeReason)
	}
	// 同设备第二条活跃租约可同时持有 fs（0408 索引排除 fs）。
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at)
		VALUES ('l_0409_second', 'mac1', 'tok_b', 600, ?, ?)`, time.Now().Unix(), time.Now().Unix()+3600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO lease_resources(lease_id, device, resource)
		VALUES ('l_0409_second', 'mac1', 'fs')`); err != nil {
		t.Fatalf("second active lease must hold fs on the same device: %v", err)
	}
	// 独占资源仍被 lease_resources_active 唯一索引拦截。
	assertOccupancyIndex(t, h.g.db, "l_0409_active", "echo")
	// 0409 列就位且历史行取默认值。
	var failed sql.NullInt64
	var errText string
	if err := h.g.db.QueryRow(`SELECT reclaim_failed_at, reclaim_error FROM lease_resources
		WHERE lease_id = 'l_0409_active' AND resource = 'fs'`).Scan(&failed, &errText); err != nil {
		t.Fatal(err)
	}
	if failed.Valid || errText != "" {
		t.Fatalf("migrated rows must default to NULL/empty: failed=%v err=%q", failed.Valid, errText)
	}
}

func TestMigration0413SplitsBootReadiness(t *testing.T) {
	t.Parallel()
	db := occupancyDB(t, t.TempDir())
	seedMigrationsBefore(t, db, "sql/0413_")
	if _, err := db.Exec(`INSERT INTO devices(name, node_token_id, boot_id, status, created_at)
		VALUES ('mac1', 'node', 'boot-a', 'offline', 1);
		INSERT INTO resource_states(device, resource, state, detail, reason, since, updated_at) VALUES
		('mac1', 'echo', 'tool_unavailable', 'boot_readiness', 'echo down', 11, 12),
		('mac1', 'exec', 'tool_unavailable', 'reclaim_readiness', 'reclaim failed health', 21, 22),
		('mac1', 'desktop:cua', 'quarantined', 'boot_readiness', 'clean not proven', 31, 32),
		('mac1', 'browser:webbridge:work', 'tool_unavailable', '', 'legacy fault', 41, 42)`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	var boot, reason string
	var ready bool
	var since, updated int64
	if err := db.QueryRow(`SELECT boot_id, ready, reason, since, updated_at FROM resource_readiness
		WHERE device = 'mac1' AND resource = 'echo'`).Scan(&boot, &ready, &reason, &since, &updated); err != nil || boot != "boot-a" || ready || reason != "echo down" || since != 11 || updated != 12 {
		t.Fatalf("migrated boot fault boot=%q ready=%t reason=%q since=%d updated=%d err=%v", boot, ready, reason, since, updated, err)
	}
	for _, tc := range []struct {
		resource, state, detail, reason string
		since, updated                  int64
	}{
		{"exec", lease.StateToolUnavail, "reclaim_readiness", "reclaim failed health", 21, 22},
		{"desktop:cua", lease.StateQuarantined, "boot_readiness", "clean not proven", 31, 32},
		{"browser:webbridge:work", lease.StateToolUnavail, "", "legacy fault", 41, 42},
	} {
		var state, detail string
		if err := db.QueryRow(`SELECT state, detail, reason, since, updated_at FROM resource_states
			WHERE device = 'mac1' AND resource = ?`, tc.resource).Scan(&state, &detail, &reason, &since, &updated); err != nil ||
			state != tc.state || detail != tc.detail || reason != tc.reason || since != tc.since || updated != tc.updated {
			t.Fatalf("persistent %s changed: %q / %q / %q / %d / %d, err=%v", tc.resource, state, detail, reason, since, updated, err)
		}
	}
	var live, persistent int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM resource_readiness), (SELECT count(*) FROM resource_states)`).Scan(&live, &persistent); err != nil || live != 1 || persistent != 3 {
		t.Fatalf("migration partition: live=%d persistent=%d err=%v", live, persistent, err)
	}
}

func TestMigration0414NormalizesReclaimReason(t *testing.T) {
	t.Parallel()
	db := occupancyDB(t, t.TempDir())
	seedMigrationsBefore(t, db, "sql/0414_")
	if _, err := db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at, reclaim_reason, end_reason)
		VALUES ('l_legacy', 'mac1', 'tok', 60, 1, 61, 'webbridge_lost', 'webbridge_lost'),
		       ('l_other', 'mac1', 'tok', 60, 1, 61, 'revoke', 'revoke');
		INSERT INTO lease_resources(lease_id, device, resource, reclaim_reason) VALUES
		('l_legacy', 'mac1', 'browser:webbridge:work', 'webbridge_lost'), ('l_other', 'mac1', 'echo', 'revoke');
		INSERT INTO resource_states(device, resource, state, reason, updated_at) VALUES
		('mac1', 'browser:webbridge:work', 'quarantined', 'webbridge_lost', 1), ('mac1', 'echo', 'quarantined', 'revoke', 1);
		INSERT INTO reclaim_self_heal_audit(device, lease_id, resource, original_reason, healed_at) VALUES
		('mac1', 'l_legacy', 'browser:webbridge:work', 'webbridge_lost', 1), ('mac1', 'l_other', 'echo', 'revoke', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`SELECT reclaim_reason FROM leases ORDER BY id`,
		`SELECT end_reason FROM leases ORDER BY id`,
		`SELECT reclaim_reason FROM lease_resources ORDER BY lease_id`,
		`SELECT reason FROM resource_states ORDER BY resource`,
		`SELECT original_reason FROM reclaim_self_heal_audit ORDER BY lease_id`,
	} {
		var lost, other string
		if err := db.QueryRow(`SELECT (`+query+` LIMIT 1), (`+query+` LIMIT 1 OFFSET 1)`).Scan(&lost, &other); err != nil || lost != proto.ReclaimResourceLost || other != proto.ReclaimRevoke {
			t.Fatalf("%s: migrated=%q unchanged=%q err=%v", query, lost, other, err)
		}
	}
}
