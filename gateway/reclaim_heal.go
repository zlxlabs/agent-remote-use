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
	if msg.Device != device || msg.LeaseID == "" || len(msg.Resources) == 0 {
		reject("invalid device, lease_id, or resources")
		return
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

	g.mu.Lock()
	defer g.mu.Unlock()
	tx, err := g.db.Begin()
	if err != nil {
		reject("transaction begin: " + err.Error())
		return
	}
	defer tx.Rollback()
	states := make([]resourceStateRow, 0, len(msg.Resources))
	for _, resource := range msg.Resources {
		var state resourceStateRow
		state.Device = device
		state.Resource = resource
		if err := tx.QueryRow(`SELECT state, reason, lease_id, detail
			FROM resource_states WHERE device = ? AND resource = ?`, device, resource).
			Scan(&state.State, &state.Reason, &state.LeaseID, &state.Detail); err != nil {
			reject("resource state lookup resource=" + resource + ": " + err.Error())
			return
		}
		if state.State != lease.StateQuarantined || state.Reason != quarantineReclaimFailed ||
			state.LeaseID != msg.LeaseID || state.Detail != msg.OriginalReason {
			reject("resource state mismatch resource=" + resource)
			return
		}
		states = append(states, state)
	}
	healedAt := g.clock.Now().UTC().Unix()
	for _, state := range states {
		originalReason := state.Reason + ": " + state.Detail
		result, err := tx.Exec(`DELETE FROM resource_states
			WHERE device = ? AND resource = ? AND state = ? AND reason = ? AND lease_id = ? AND detail = ?`,
			state.Device, state.Resource, lease.StateQuarantined, quarantineReclaimFailed,
			msg.LeaseID, msg.OriginalReason)
		if err != nil {
			reject("resource state clear resource=" + state.Resource + ": " + err.Error())
			return
		}
		cleared, err := result.RowsAffected()
		if err != nil {
			reject("resource state clear count resource=" + state.Resource + ": " + err.Error())
			return
		}
		if cleared != 1 {
			reject("resource state changed during heal resource=" + state.Resource)
			return
		}
		if err := finishResourceOccupancy(tx, state.LeaseID, device, state.Resource, healedAt); err != nil {
			reject("resource occupancy release resource=" + state.Resource + ": " + err.Error())
			return
		}
		if _, err := tx.Exec(`INSERT INTO reclaim_self_heal_audit
			(device, lease_id, resource, original_reason, healed_at) VALUES (?, ?, ?, ?, ?)`,
			device, msg.LeaseID, state.Resource, originalReason, healedAt); err != nil {
			reject("audit write resource=" + state.Resource + ": " + err.Error())
			return
		}
	}
	if err := tx.Commit(); err != nil {
		reject("transaction commit: " + err.Error())
		return
	}
	for _, state := range states {
		proto.Log("-", msg.LeaseID, device, "reclaim-self-heal accepted resource="+state.Resource+
			" original_reason="+state.Reason+": "+state.Detail+" healed_at="+strconv.FormatInt(healedAt, 10))
	}
}
