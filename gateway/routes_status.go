package gateway

import (
	"net/http"
	"sort"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(statusRoutes()...) }

func statusRoutes() []route {
	return []route{
		{method: "GET", path: "/v1/status", kinds: agentOrAdmin, fn: handleStatus},
	}
}

const statusStateHeld = "held"

type statusHolding struct {
	LeaseID       string
	Device        string
	Resource      string
	ExpiresAt     int64
	HolderTokenID string
	HolderUser    string
	HolderLabel   string
}

func handleStatus(g *Gateway, id *identity, w http.ResponseWriter, _ *http.Request) {
	devs, err := g.listDevices()
	if err != nil {
		writeErr(w, err)
		return
	}
	states, err := g.loadResourceStateRows()
	if err != nil {
		writeErr(w, err)
		return
	}
	holdings, err := g.loadStatusHoldings()
	if err != nil {
		writeErr(w, err)
		return
	}
	isAdmin := id.kind == proto.KindAdmin
	holdByDev := make(map[string]map[string]statusHolding)
	for _, h := range holdings {
		m := holdByDev[h.Device]
		if m == nil {
			m = make(map[string]statusHolding)
			holdByDev[h.Device] = m
		}
		m[h.Resource] = h
	}
	byDevice := make(map[string][]map[string]any)
	seen := make(map[string]map[string]bool)
	for _, s := range states {
		row := statusStateRow(s, holdByDev[s.Device])
		byDevice[s.Device] = append(byDevice[s.Device], row)
		if seen[s.Device] == nil {
			seen[s.Device] = make(map[string]bool)
		}
		seen[s.Device][s.Resource] = true
	}
	for _, h := range holdings {
		if seen[h.Device][h.Resource] {
			continue
		}
		row := map[string]any{
			"resource":     h.Resource,
			"state":        statusStateHeld,
			"lease_id":     h.LeaseID,
			"expires_at":   h.ExpiresAt,
			"holder_label": h.HolderLabel,
		}
		if isAdmin {
			row["holder_user"] = h.HolderUser
			row["holder_token_id"] = h.HolderTokenID
		}
		byDevice[h.Device] = append(byDevice[h.Device], row)
	}
	g.mu.Lock()
	for _, d := range devs {
		if d.Status != proto.DeviceOnline || g.conns[d.Name] == nil {
			continue
		}
		for resource := range g.resourceAdapters[d.Name] {
			if seen[d.Name][resource] {
				continue
			}
			if _, held := holdByDev[d.Name][resource]; held {
				continue
			}
			byDevice[d.Name] = append(byDevice[d.Name], map[string]any{
				"resource": resource,
				"state":    lease.StateAvailable,
			})
		}
	}
	g.mu.Unlock()
	for _, res := range byDevice {
		sort.Slice(res, func(i, j int) bool {
			return res[i]["resource"].(string) < res[j]["resource"].(string)
		})
	}
	list := make([]map[string]any, 0, len(devs))
	for _, d := range devs {
		g.mu.Lock()
		desktopOnly := g.desktopOnly[d.Name]
		g.mu.Unlock()
		item := map[string]any{
			"name":             d.Name,
			"status":           d.Status,
			"desktop_only":     desktopOnly,
			"protocol_version": d.ProtocolVersion,
			"boot_id":          d.BootID,
		}
		if d.LastSeen.Valid {
			item["last_seen"] = d.LastSeen.Int64
		}
		res := byDevice[d.Name]
		if res == nil {
			res = []map[string]any{}
		}
		item["resources"] = res
		list = append(list, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": list})
}

func statusStateRow(s resourceStateRow, holds map[string]statusHolding) map[string]any {
	row := map[string]any{"resource": s.Resource, "state": s.State}
	if s.State == lease.StateQuarantined {
		if s.Reason != "" {
			row["reason"] = s.Reason
		}
		if s.Since != 0 {
			row["since"] = s.Since
		}
		if s.LeaseID != "" {
			row["lease_id"] = s.LeaseID
		}
		if s.Detail != "" {
			row["detail"] = s.Detail
		}
	}
	if h, ok := holds[s.Resource]; ok {
		if _, exists := row["lease_id"]; !exists && h.LeaseID != "" {
			row["lease_id"] = h.LeaseID
		}
		if h.LeaseID != "" {
			// 被持有行对所有可见该行的令牌展示持有者标签（#215）。
			row["holder_label"] = h.HolderLabel
		}
	}
	return row
}

func (g *Gateway) loadStatusHoldings() ([]statusHolding, error) {
	rows, err := g.db.Query(`SELECT l.id, l.device, r.resource, l.expires_at, l.holder_token_id, IFNULL(t.user_id, ''), IFNULL(l.holder_label, '')
		FROM leases l
		JOIN lease_resources r ON r.lease_id = l.id
		LEFT JOIN tokens t ON t.id = l.holder_token_id
		WHERE (l.released_at IS NULL OR l.reclaim_pending_at IS NOT NULL) AND r.released_at IS NULL
		ORDER BY l.device, r.resource`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []statusHolding
	for rows.Next() {
		var h statusHolding
		if err := rows.Scan(&h.LeaseID, &h.Device, &h.Resource, &h.ExpiresAt, &h.HolderTokenID, &h.HolderUser, &h.HolderLabel); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
