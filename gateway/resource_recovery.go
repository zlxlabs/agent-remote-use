package gateway

import (
	"database/sql"

	"github.com/zlxlabs/agent-remote-use/lease"
)

// restoreResourcesLocked is the sole exit from reclaim/quarantine into availability.
// The caller holds g.mu from validation through commit and queue dispatch. An empty
// requiredState allows clearing a missing row (e.g. a companion resource).
func (g *Gateway) restoreResourcesLocked(tx *sql.Tx, device, leaseID, requiredState string, resources []string, terminalChanged bool) ([]*lease.Lease, error) {
	now := g.clock.Now().UTC()
	restored := false
	for _, resource := range resources {
		res, err := tx.Exec(`DELETE FROM resource_states WHERE device = ? AND resource = ? AND (? = '' OR state = ?)`,
			device, resource, requiredState, requiredState)
		if err != nil {
			return nil, err
		}
		if requiredState != "" {
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if n == 0 {
				continue
			}
		}
		if leaseID != "" {
			if err := finishResourceOccupancy(tx, leaseID, device, resource, now.Unix()); err != nil {
				return nil, err
			}
		}
		restored = true
	}
	if err := tx.Commit(); err != nil || !restored && !terminalChanged {
		return nil, err
	}
	return g.pumpLocked(now, device)
}

// Deliver outside g.mu: WebSocket writes may block and pushLeaseTo takes g.mu.
func (g *Gateway) pushLeaseGrants(granted []*lease.Lease) {
	for _, l := range granted {
		g.mu.Lock()
		sess := g.conns[l.Device]
		g.mu.Unlock()
		if sess != nil {
			g.pushLeaseTo(sess, l, "grant")
		}
	}
}
