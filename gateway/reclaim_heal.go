package gateway

import (
	"strconv"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// applyReclaimHeal 只接受仍以同一 lease_id 被隔离、且原详情明确为 inflight 的
// 自愈事件；一个批次在同一事务内全量核验、清除并留审计，部分成功不放行。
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
	rows, err := tx.Query(`SELECT resource, dispatch_id, boot_id FROM reclaim_stuck_calls WHERE lease_id = ?`, msg.LeaseID)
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
	terminalChanged := false
	for _, state := range states {
		originalReason := state.Reason + ": " + state.Detail
		if _, err := tx.Exec(`INSERT INTO reclaim_self_heal_audit
			(device, lease_id, resource, original_reason, healed_at) VALUES (?, ?, ?, ?, ?)`,
			device, msg.LeaseID, state.Resource, originalReason, healedAt); err != nil {
			reject("audit write resource=" + state.Resource + ": " + err.Error())
			return
		}
		reason, err := reclaimDisposition(tx, device, msg.LeaseID, state.Resource, proto.ReclaimRevalidate)
		if err != nil {
			reject("resource disposition: " + err.Error())
			return
		}
		if reason != "" {
			if err := g.persistQuarantine(tx, device, state.Resource, reason, msg.LeaseID, "", "", false); err != nil {
				reject("resource quarantine: " + err.Error())
				return
			}
			proto.Log("-", msg.LeaseID, device, "reclaim-disposition-quarantined resource="+state.Resource+" reason="+reason)
			terminalChanged = true
		} else {
			ready = append(ready, state.Resource)
		}
	}
	granted, err = g.restoreResourcesLocked(tx, device, msg.LeaseID, lease.StateQuarantined, ready, terminalChanged)
	if err != nil {
		reject("resource recovery: " + err.Error())
		return
	}
	for _, state := range states {
		proto.Log("-", msg.LeaseID, device, "reclaim-self-heal accepted resource="+state.Resource+
			" original_reason="+state.Reason+": "+state.Detail+" healed_at="+strconv.FormatInt(healedAt, 10))
	}
}
