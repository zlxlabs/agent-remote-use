package gateway

import (
	"strconv"
	"strings"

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
	prefix := proto.ReclaimStepInflight + ": "
	if !strings.HasPrefix(msg.OriginalReason, prefix) {
		reject("original reason is not inflight quarantine")
		return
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
			state.LeaseID != msg.LeaseID || state.Detail != msg.OriginalReason || bootID != msg.BootID {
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
	}
	if err := rows.Err(); err != nil {
		reject("reclaim_stuck_calls read: " + err.Error())
		return
	}
	healedAt := g.clock.Now().UTC().Unix()
	for _, state := range states {
		originalReason := state.Reason + ": " + state.Detail
		if _, err := tx.Exec(`INSERT INTO reclaim_self_heal_audit
			(device, lease_id, resource, original_reason, healed_at) VALUES (?, ?, ?, ?, ?)`,
			device, msg.LeaseID, state.Resource, originalReason, healedAt); err != nil {
			reject("audit write resource=" + state.Resource + ": " + err.Error())
			return
		}
	}
	granted, err = g.restoreResourcesLocked(tx, device, msg.LeaseID, lease.StateQuarantined, msg.Resources)
	if err != nil {
		reject("resource recovery: " + err.Error())
		return
	}
	for _, state := range states {
		proto.Log("-", msg.LeaseID, device, "reclaim-self-heal accepted resource="+state.Resource+
			" original_reason="+state.Reason+": "+state.Detail+" healed_at="+strconv.FormatInt(healedAt, 10))
	}
}
