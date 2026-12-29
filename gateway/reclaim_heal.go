package gateway

import (
	"strconv"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// applyReclaimHeal validates the current quarantine and returned calls before
// settling any resource. Companion failure state belongs to the lease, not the device.
func (g *Gateway) applyReclaimHeal(device string, msg proto.WSMessage) {
	reject := func(reason string) {
		proto.Log("-", msg.LeaseID, device, "reclaim-self-heal rejected "+reason)
	}
	if msg.Device != device || msg.LeaseID == "" || len(msg.Resources) == 0 || msg.BootID == "" {
		reject("invalid device, lease_id, resources, or boot_id")
		return
	}
	if msg.ReturnedDispatchIDs == nil {
		reject("protocol error: missing returned_dispatch_ids")
		return
	}
	returned := make(map[string]struct{}, len(*msg.ReturnedDispatchIDs))
	for _, id := range *msg.ReturnedDispatchIDs {
		if id == "" {
			reject("protocol error: empty returned dispatch_id")
			return
		}
		returned[id] = struct{}{}
	}
	seen := make(map[string]struct{}, len(msg.Resources))
	for _, resource := range msg.Resources {
		if resource == "" {
			reject("empty resource")
			return
		}
		if _, duplicate := seen[resource]; duplicate {
			reject("duplicate resource=" + resource)
			return
		}
		seen[resource] = struct{}{}
	}

	var granted []*lease.Lease
	g.mu.Lock()
	defer func() {
		g.mu.Unlock()
		g.pushLeaseGrants(granted)
	}()
	tx, err := g.db.Begin()
	if err != nil {
		reject("transaction begin: " + err.Error())
		return
	}
	defer tx.Rollback()
	states := make([]resourceStateRow, 0, len(msg.Resources))
	for _, resource := range msg.Resources {
		var state resourceStateRow
		var bootID string
		state.Device = device
		state.Resource = resource
		if lease.IsCompanion(resource) {
			err := tx.QueryRow(`SELECT reclaim_error FROM lease_resources
				WHERE lease_id = ? AND device = ? AND resource = ? AND holder_released_at IS NOT NULL
				AND released_at IS NULL AND reclaim_failed_at IS NOT NULL AND reclaim_boot_id = ?`,
				msg.LeaseID, device, resource, msg.BootID).Scan(&state.Detail)
			if err != nil {
				reject("companion failure or boot_id mismatch resource=" + resource + ": " + err.Error())
				return
			}
			state.Reason = quarantineReclaimFailed
			states = append(states, state)
			continue
		}
		if err := tx.QueryRow(`SELECT state, reason, lease_id, detail, reclaim_boot_id
			FROM resource_states WHERE device = ? AND resource = ?`, device, resource).
			Scan(&state.State, &state.Reason, &state.LeaseID, &state.Detail, &bootID); err != nil {
			reject("resource state lookup resource=" + resource + ": " + err.Error())
			return
		}
		if state.State != lease.StateQuarantined || state.Reason != quarantineReclaimFailed ||
			state.LeaseID != msg.LeaseID || bootID != msg.BootID {
			reject("resource state or boot_id mismatch resource=" + resource)
			return
		}
		states = append(states, state)
	}
	rows, err := tx.Query(`SELECT resource, dispatch_id, boot_id FROM reclaim_stuck_calls WHERE lease_id = ? AND settled_at IS NULL`, msg.LeaseID)
	if err != nil {
		reject("reclaim_stuck_calls lookup: " + err.Error())
		return
	}
	defer rows.Close()
	provedCalls := 0
	for rows.Next() {
		var resource, id, bootID string
		if err := rows.Scan(&resource, &id, &bootID); err != nil {
			reject("reclaim_stuck_calls scan: " + err.Error())
			return
		}
		if _, targeted := seen[resource]; !targeted {
			continue
		}
		if _, proved := returned[id]; !proved || bootID != msg.BootID {
			reject("reclaim_stuck_calls not proven returned resource=" + resource + " dispatch_id=" + id)
			return
		}
		provedCalls++
	}
	if err := rows.Err(); err != nil {
		reject("reclaim_stuck_calls read: " + err.Error())
		return
	}
	if provedCalls == 0 {
		reject("no reclaim_stuck_calls proof")
		return
	}
	healedAt := g.clock.Now().UTC().Unix()
	var ready []string
	for _, state := range states {
		originalReason := state.Reason + ": " + state.Detail
		if _, err := tx.Exec(`INSERT INTO reclaim_self_heal_audit
			(device, lease_id, resource, original_reason, healed_at) VALUES (?, ?, ?, ?, ?)`,
			device, msg.LeaseID, state.Resource, originalReason, healedAt); err != nil {
			reject("audit write resource=" + state.Resource + ": " + err.Error())
			return
		}
		if lease.IsCompanion(state.Resource) {
			if err := finishResourceOccupancy(tx, msg.LeaseID, device, state.Resource, healedAt); err != nil {
				reject("companion recovery: " + err.Error())
				return
			}
			continue
		}
		reason, err := reclaimDisposition(tx, device, msg.LeaseID, state.Resource, proto.ReclaimRevalidate)
		if err != nil {
			reject("resource disposition: " + err.Error())
			return
		}
		if reason != "" {
			if err := g.persistQuarantine(tx, device, state.Resource, reason, msg.LeaseID, "", "", false, nil); err != nil {
				reject("resource quarantine: " + err.Error())
				return
			}
			proto.Log("-", msg.LeaseID, device, "reclaim-disposition-quarantined resource="+state.Resource+" reason="+reason)
		} else {
			ready = append(ready, state.Resource)
		}
	}
	granted, err = g.restoreResourcesLocked(tx, device, msg.LeaseID, lease.StateQuarantined, ready)
	if err != nil {
		reject("resource recovery: " + err.Error())
		return
	}
	for _, state := range states {
		proto.Log("-", msg.LeaseID, device, "reclaim-self-heal accepted resource="+state.Resource+
			" original_reason="+state.Reason+": "+state.Detail+" healed_at="+strconv.FormatInt(healedAt, 10))
	}
}
