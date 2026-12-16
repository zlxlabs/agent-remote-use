package gateway

import (
	"database/sql"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestMigratedReclaimPreservesEndReason(t *testing.T) {
	for _, tc := range []struct {
		name, initial, reclaim, want string
	}{
		{"revoke", "unknown", proto.ReclaimRevoke, proto.ReclaimRevoke},
		{"restart", "unknown", proto.ReclaimRestart, proto.ReclaimRestart},
		{"release", "unknown", proto.ReclaimRelease, proto.ReclaimRelease},
		{"empty end reason", "", proto.ReclaimRevoke, proto.ReclaimRevoke},
		{"known end reason", proto.ReclaimRelease, proto.ReclaimRevoke, proto.ReclaimRelease},
		{"empty reclaim reason", "unknown", "", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db := occupancyDB(t, dir)
			id, _, _ := seedLegacyPendingOccupancy(t, db)
			if _, err := db.Exec(`UPDATE leases SET reclaim_reason = ? WHERE id = ?`, tc.reclaim, id); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			h := startGatewayAt(t, dir)
			var migrated string
			if err := h.g.db.QueryRow(`SELECT end_reason FROM leases WHERE id = ?`, id).Scan(&migrated); err != nil || migrated != "unknown" {
				t.Fatalf("migration end_reason=%q err=%v, want unknown", migrated, err)
			}
			if _, err := h.g.db.Exec(`UPDATE leases SET end_reason = ? WHERE id = ?`, tc.initial, id); err != nil {
				t.Fatal(err)
			}
			if err := h.g.clearCompletedReclaim(id); err != nil {
				t.Fatal(err)
			}
			var end, reclaim string
			var pending sql.NullInt64
			if err := h.g.db.QueryRow(`SELECT end_reason, reclaim_reason, reclaim_pending_at FROM leases WHERE id = ?`, id).Scan(&end, &reclaim, &pending); err != nil {
				t.Fatal(err)
			}
			if end != tc.initial || reclaim != tc.reclaim || !pending.Valid {
				t.Fatalf("unfinished: end=%q reclaim=%q pending=%v, want %q/%q/pending", end, reclaim, pending.Valid, tc.initial, tc.reclaim)
			}
			if err := finishResourceOccupancy(h.g.db, id, "mac1", "echo", h.g.clock.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			if err := h.g.clearCompletedReclaim(id); err != nil {
				t.Fatal(err)
			}
			if err := h.g.db.QueryRow(`SELECT end_reason, reclaim_reason, reclaim_pending_at FROM leases WHERE id = ?`, id).Scan(&end, &reclaim, &pending); err != nil {
				t.Fatal(err)
			}
			if end != tc.want || reclaim != "" || pending.Valid {
				t.Errorf("finished: end=%q reclaim=%q pending=%v, want %q/empty/cleared", end, reclaim, pending.Valid, tc.want)
			}
		})
	}
}
