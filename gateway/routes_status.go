package gateway

import (
	"database/sql"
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

const (
	statusStateHeld        = "held"
	statusStateUnavailable = "unavailable"
)

type statusHolding struct {
	LeaseID       string
	Device        string
	Resource      string
	ExpiresAt     int64
	HolderTokenID string
	HolderUser    string
	HolderLabel   string
	Draining      bool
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
	// 隔离行标注触发租约的持有者标签（#236）；旧租约无标签时省略字段。
	holderLabels, err := g.quarantineHolderLabels(states)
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
		row := statusStateRow(s, holdByDev[s.Device], holderLabels)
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
		if h.Draining && !lease.IsCompanion(h.Resource) {
			row["state"] = lease.StateDraining
		}
		if isAdmin {
			row["holder_user"] = h.HolderUser
			row["holder_token_id"] = h.HolderTokenID
		}
		byDevice[h.Device] = append(byDevice[h.Device], row)
	}
	g.mu.Lock()
	for _, d := range devs {
		if g.conns[d.Name] == nil {
			continue
		}
		for resource := range g.resourceAdapters[d.Name] {
			if seen[d.Name][resource] {
				continue
			}
			if _, held := holdByDev[d.Name][resource]; held {
				continue
			}
			row := map[string]any{"resource": resource}
			if g.deviceAllowsResource(&d, resource) {
				row["state"] = lease.StateAvailable
			} else {
				row["state"] = statusStateUnavailable
				row["reason"] = d.Status
			}
			byDevice[d.Name] = append(byDevice[d.Name], row)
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

// statusStateRow 渲染一行资源状态。tool_unavailable 行展示资源就绪原因；隔离行把触发租约写成 caused_by_lease /
// caused_by_holder（#236）：触发隔离的租约通常早已释放，裸 lease_id 会与
// 被持有行同名，读者无法区分「还有人占着」与「历史租约留下的隔离」。
// 被持有行（state=leased 等 holds 命中）的 lease_id / holder_label 不变。
func statusStateRow(s resourceStateRow, holds map[string]statusHolding, holderLabels map[string]string) map[string]any {
	row := map[string]any{"resource": s.Resource, "state": s.State}
	if s.State == lease.StateQuarantined {
		if s.Reason != "" {
			row["reason"] = s.Reason
		}
		if s.Since != 0 {
			row["since"] = s.Since
		}
		if s.LeaseID != "" {
			row["caused_by_lease"] = s.LeaseID
			if label := holderLabels[s.LeaseID]; label != "" {
				row["caused_by_holder"] = label
			}
		}
		if s.Detail != "" {
			row["detail"] = s.Detail
		}
		// 隔离资源不再被持有（互斥不放行，触发租约已回收）；不合并 holds
		// 字段，避免把 lease_id / holder_label 又加回隔离行。
		return row
	}
	if s.State == lease.StateToolUnavail && s.Reason != "" {
		row["reason"] = s.Reason
	}
	if h, ok := holds[s.Resource]; ok {
		if h.LeaseID != "" {
			row["lease_id"] = h.LeaseID
			// 被持有行对所有可见该行的令牌展示持有者标签（#215）。
			row["holder_label"] = h.HolderLabel
		}
	}
	return row
}

// quarantineHolderLabels 批量查隔离行触发租约的持有者标签；标签为空
// （#215 之前的旧租约）不进 map，展示侧省略 caused_by_holder。
func (g *Gateway) quarantineHolderLabels(states []resourceStateRow) (map[string]string, error) {
	var ids []string
	for _, s := range states {
		if s.State == lease.StateQuarantined && s.LeaseID != "" {
			ids = append(ids, s.LeaseID)
		}
	}
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		var label string
		if err := g.db.QueryRow(`SELECT IFNULL(holder_label, '') FROM leases WHERE id = ?`, id).Scan(&label); err != nil {
			if err == sql.ErrNoRows {
				// 触发租约行已被保留策略清掉：标签省略，不失败。
				continue
			}
			return nil, err
		}
		if label != "" {
			out[id] = label
		}
	}
	return out, nil
}

func (g *Gateway) loadStatusHoldings() ([]statusHolding, error) {
	rows, err := g.db.Query(`SELECT l.id, l.device, r.resource, l.expires_at, l.holder_token_id, IFNULL(t.user_id, ''), IFNULL(l.holder_label, ''), r.holder_released_at IS NOT NULL
		FROM leases l
		JOIN lease_resources r ON r.lease_id = l.id
		LEFT JOIN tokens t ON t.id = l.holder_token_id
		WHERE r.released_at IS NULL
		ORDER BY l.device, r.resource`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []statusHolding
	for rows.Next() {
		var h statusHolding
		if err := rows.Scan(&h.LeaseID, &h.Device, &h.Resource, &h.ExpiresAt, &h.HolderTokenID, &h.HolderUser, &h.HolderLabel, &h.Draining); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
