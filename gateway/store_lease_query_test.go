package gateway

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
)

type leaseQueryRecorder struct {
	db interface {
		Query(string, ...any) (*sql.Rows, error)
	}
	resourceSQL     string
	resourceArgs    []any
	resourceQueries int
}

func (r *leaseQueryRecorder) Query(query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "FROM lease_resources") {
		r.resourceSQL = query
		r.resourceArgs = append([]any(nil), args...)
		r.resourceQueries++
	}
	return r.db.Query(query, args...)
}

func TestQueryLeasesLimitsResourceRows(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	token := h.createAgent(t, "mac1:echo", "mac1:fs")
	identity, err := h.g.lookupToken(token)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	for i := 0; i < 102; i++ {
		id := fmt.Sprintf("lease-%03d", i)
		l := lease.Acquire(now, id, "mac1", identity.tokenID, []string{"echo", "fs"}, time.Minute)
		if err := h.g.insertLease(l); err != nil {
			t.Fatal(err)
		}
		if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = 1700000001, holder_released_at = 1700000000, reclaim_reason = 'expired' WHERE lease_id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := h.g.db.Exec(`UPDATE leases SET released_at = 1700000001 WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	// Two pending leases include returned, partially returned and failed resources.
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = NULL, reclaim_pending_at = 1700000002 WHERE id IN ('lease-100', 'lease-101')`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = NULL, reclaim_failed_at = 1700000003, reclaim_error = 'cleanup failed' WHERE lease_id = 'lease-100' AND resource = 'fs'`); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, where       string
		args              []any
		leases, resources int
		tx                bool
	}{
		{"single", "WHERE id = ?", []any{"lease-100"}, 1, 2, false},
		{"empty sweep", "WHERE released_at IS NULL AND reclaim_pending_at IS NULL AND expires_at < ?", []any{now.Unix()}, 0, 0, false},
		{"pending transaction", "WHERE reclaim_pending_at IS NOT NULL ORDER BY id", nil, 2, 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var db interface {
				Query(string, ...any) (*sql.Rows, error)
			} = h.g.db
			if tc.tx {
				tx, err := h.g.db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				db = tx
			}
			recorder := &leaseQueryRecorder{db: db}
			got, err := queryLeases(recorder, tc.where, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.leases {
				t.Fatalf("leases=%d want %d", len(got), tc.leases)
			}
			if tc.leases == 0 {
				if recorder.resourceQueries != 0 {
					t.Fatalf("empty selection issued %d resource queries", recorder.resourceQueries)
				}
				return
			}
			if recorder.resourceQueries != 1 {
				t.Fatalf("resource queries=%d want 1", recorder.resourceQueries)
			}
			rows, err := db.Query(recorder.resourceSQL, recorder.resourceArgs...)
			if err != nil {
				t.Fatal(err)
			}
			resourceRows, err := scanLeaseResources(rows)
			if err != nil {
				t.Fatal(err)
			}
			if len(resourceRows) != tc.resources {
				t.Fatalf("resource query returned %d rows, want %d", len(resourceRows), tc.resources)
			}
			selected := map[string]bool{}
			for _, l := range got {
				selected[l.ID] = true
			}
			for _, row := range resourceRows {
				if !selected[row.LeaseID] {
					t.Fatalf("unselected lease resource: %s", row.LeaseID)
				}
			}
			plan, err := db.Query("EXPLAIN QUERY PLAN "+recorder.resourceSQL, recorder.resourceArgs...)
			if err != nil {
				t.Fatal(err)
			}
			defer plan.Close()
			indexed := false
			for plan.Next() {
				var id, parent, unused int
				var detail string
				if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(detail, "SEARCH lease_resources USING INDEX") && strings.Contains(detail, "lease_id=?") {
					indexed = true
				}
			}
			if err := plan.Err(); err != nil {
				t.Fatal(err)
			}
			if !indexed {
				t.Fatal("resource query does not search by lease_id index")
			}
			first := got[0].Resources
			if len(first) != 2 || first[0].Name != "echo" || first[1].Name != "fs" || first[0].ReleasedAt == nil || first[0].HolderReleasedAt == nil || first[0].ReclaimReason != "expired" || first[1].ReleasedAt != nil || first[1].HolderReleasedAt == nil || first[1].ReclaimReason != "expired" || first[1].ReclaimFailedAt == nil || first[1].ReclaimError != "cleanup failed" {
				t.Fatalf("resource state/order lost: %+v", first)
			}
		})
	}
	if swept, err := h.g.sweepExpired(now); err != nil || len(swept) != 0 {
		t.Fatalf("empty sweep: %d, %v", len(swept), err)
	}
}
