package gateway

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(adminRoutes()...) }

func adminRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/admin/tokens", kinds: adminOnly, fn: handleTokenCreate},
		{method: "GET", path: "/v1/admin/tokens", kinds: adminOnly, fn: handleTokenList},
		{method: "GET", path: "/v1/admin/calls", kinds: adminOnly, fn: handleAdminCallsList},
		{method: "POST", path: "/v1/admin/tokens/revoke", kinds: adminOnly, fn: handleTokenRevoke},
		{method: "POST", path: "/v1/admin/tokens/grant", kinds: adminOnly, fn: handleTokenGrant},
		{method: "POST", path: "/v1/admin/devices", kinds: adminOnly, fn: handleDeviceAdd},
		{method: "POST", path: "/v1/admin/leases/revoke", kinds: adminOnly, fn: handleLeaseRevoke},
		{method: "POST", path: "/v1/admin/devices/clear", kinds: adminOnly, fn: handleDeviceClear},
		{method: "POST", path: "/v1/admin/devices/disable", kinds: adminOnly, fn: handleDeviceDisable},
		{method: "POST", path: "/v1/admin/devices/enable", kinds: adminOnly, fn: handleDeviceEnable},
		{method: "POST", path: "/v1/admin/devices/retoken", kinds: adminOnly, fn: handleDeviceRetoken},
	}
}

// handleLeaseRevoke 强制回收（aru admin lease revoke）：立即成功并标记待回收，
// 走与过期/归还/节点重启相同的回收序列；设备离线时由 hello 补发。
func handleLeaseRevoke(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		LeaseID string `json:"lease_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.LeaseID == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "lease_id required"))
		return
	}
	g.mu.Lock()
	l, err := g.getLease(req.LeaseID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	now := g.clock.Now().UTC()
	if l.ReleasedAt != nil && l.ReclaimPendingAt == nil {
		// 已正常结束且无待清理现场：幂等返回。
		g.mu.Unlock()
		writeJSON(w, http.StatusOK, leaseJSON(l))
		return
	}
	if l.ReclaimPendingAt == nil {
		out := lease.MarkReclaimPending(now, l, proto.ReclaimRevoke)
		if err := g.updateReclaim(out); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		l = out
	}
	online := false
	g.mu.Unlock()
	dev, err := g.getDevice(l.Device)
	if err != nil {
		writeErr(w, err)
		return
	}
	g.mu.Lock()
	online = true
	for _, resource := range l.Resources {
		if resource.ReleasedAt == nil && !g.deviceAllowsResource(dev, resource.Name) {
			online = false
			break
		}
	}
	g.mu.Unlock()
	if online {
		if err := g.startReclaim(l.Device, l.ID); err != nil {
			writeErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, leaseJSON(l))
}

// handleDeviceClear 显式解除 tool_unavailable（无需节点在线）；隔离与回收中
// 的资源仍要求重跑清理与健康检查，不能绕过节点的回收判定。
// 节点结果是异步回报的（reclaim_result），下发后未回前只能报 pending，
// 不能提前回报 cleared（reclaim_result quarantined 时资源仍隔离）。
func handleDeviceClear(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		All  bool   `json:"all"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	names, err := adminDeviceNames(g, req.Name, req.All)
	if err != nil {
		writeErr(w, err)
		return
	}
	cleared := []map[string]any{}
	pending := []map[string]any{}
	skipped := []map[string]any{}
	for _, name := range names {
		targets, deferred, inflight, available, err := g.clearTargetsForDevice(name)
		if err != nil {
			writeErr(w, err)
			return
		}
		removed, err := g.clearDeviceUnavailable(name)
		if err != nil {
			writeErr(w, err)
			return
		}
		if len(removed) > 0 {
			cleared = append(cleared, map[string]any{"device": name, "resources": removed})
		}
		_, p, s, err := g.clearDeviceResult(name, targets, deferred, inflight, available)
		if err != nil {
			writeErr(w, err)
			return
		}
		pending = append(pending, p...)
		skipped = append(skipped, s...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleared": cleared, "pending": pending, "skipped": skipped})
}

// Clear both sources atomically so a boot fault cannot resurface when a reclaim
// fault is removed. Leave boot faults masked by draining/quarantine to reclaim.
func (g *Gateway) clearDeviceUnavailable(device string) ([]string, error) {
	tx, err := g.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var removed []string
	collect := func(query string, args ...any) error {
		rows, err := tx.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var resource string
			if err := rows.Scan(&resource); err != nil {
				return err
			}
			removed = append(removed, resource)
		}
		return rows.Err()
	}
	if err := collect(`DELETE FROM resource_states WHERE device = ? AND state = ? RETURNING resource`, device, lease.StateToolUnavail); err != nil {
		return nil, err
	}
	if err := collect(`DELETE FROM resource_readiness AS r WHERE device = ? AND ready = 0 AND NOT EXISTS (
		SELECT 1 FROM resource_states s WHERE s.device = r.device AND s.resource = r.resource AND s.state <> ?)
		RETURNING resource`, device, lease.StateAvailable); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	slices.Sort(removed)
	return slices.Compact(removed), nil
}

// clearDeviceResult 对一台设备执行 clear 下发，返回 cleared/pending/skipped
// 三桶（#236）。admin clear 与持有者自解除走同一条验证下发路径；targets
// 由调用方选定（admin 全部隔离/draining 资源、持有者只取本租约触发的隔离），
// 本函数不扩大目标。响应形状与原 admin 单设备行为逐项一致：在飞资源报
// skipped、离线或设备级不可用报 skipped、无目标直接 cleared、下发失败报
// skipped（节点 offline），下发成功报 pending 等节点回执。
func (g *Gateway) clearDeviceResult(name string, targets []clearTarget, deferred []string, inflight []string, available bool) ([]map[string]any, []map[string]any, []map[string]any, error) {
	cleared := []map[string]any{}
	pending := []map[string]any{}
	skipped := []map[string]any{}
	if len(inflight) > 0 {
		// 回收/重验在飞的资源不得重复下发，等节点回执决定去向。
		skipped = append(skipped, map[string]any{
			"device": name, "reason": "reclaim in progress", "resources": inflight,
		})
	}
	var dev *deviceRow
	var err error
	if len(deferred) > 0 || !available {
		dev, err = g.getDevice(name)
		if err != nil {
			return nil, nil, nil, err
		}
		if dev.Status == proto.DeviceOffline {
			// 离线设备保持既有跳过响应，无论其是否有隔离中的资源。
			skipped = append(skipped, map[string]any{"device": name, "reason": "offline"})
			return cleared, pending, skipped, nil
		}
		if len(deferred) > 0 {
			skipped = append(skipped, map[string]any{
				"device": name, "reason": "device " + dev.Status, "resources": deferred,
			})
		}
		if !available {
			if len(deferred) == 0 {
				skipped = append(skipped, map[string]any{"device": name, "reason": "device " + dev.Status})
			}
			return cleared, pending, skipped, nil
		}
	}
	res := make([]string, len(targets))
	for i, t := range targets {
		res[i] = t.resource
	}
	if len(targets) == 0 {
		// 无隔离/draining 资源：无事可验，直接可清。
		cleared = append(cleared, map[string]any{"device": name, "resources": res})
		return cleared, pending, skipped, nil
	}
	if !g.dispatchClear(name, targets) {
		// 设备状态 online 但连接已不在（断线竞态）：跳过并报告原因，
		// 资源保持隔离。
		skipped = append(skipped, map[string]any{"device": name, "reason": "node offline"})
		return cleared, pending, skipped, nil
	}
	pending = append(pending, map[string]any{"device": name, "resources": res})
	return cleared, pending, skipped, nil
}

func handleDeviceDisable(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	handleDeviceToggle(g, w, r, true)
}

func handleDeviceEnable(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	handleDeviceToggle(g, w, r, false)
}

func adminDeviceNames(g *Gateway, name string, all bool) ([]string, error) {
	if all == (name != "") {
		return nil, proto.NewError(proto.BAD_REQUEST, "exactly one of name or all is required")
	}
	if all {
		devs, err := g.listDevices()
		if err != nil {
			return nil, err
		}
		names := make([]string, len(devs))
		for i, d := range devs {
			names[i] = d.Name
		}
		return names, nil
	}
	if _, err := g.getDevice(name); err != nil {
		return nil, err
	}
	return []string{name}, nil
}

func handleDeviceToggle(g *Gateway, w http.ResponseWriter, r *http.Request, disable bool) {
	var req struct {
		Name string `json:"name"`
		All  bool   `json:"all"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	// 锁边界显式管理：设备状态变更后的 pump 授予要在锁内完成、授予帧推送
	// （pushLeaseGrants 自取 g.mu）在锁外发，不能 defer。
	g.mu.Lock()
	names, err := adminDeviceNames(g, req.Name, req.All)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	updated := make([]map[string]string, 0, len(names))
	var changed []string
	var granted []*lease.Lease
	for _, name := range names {
		status := proto.DeviceDisabled
		if disable {
			_, err = g.db.Exec(`UPDATE devices SET reported_status = CASE WHEN disabled = 1 THEN reported_status ELSE status END,
				disabled = 1, status = ? WHERE name = ?`, proto.DeviceDisabled, name)
		} else {
			_, err = g.db.Exec(`UPDATE devices SET disabled = 0, status = COALESCE(reported_status, status) WHERE name = ?`, name)
		}
		if err != nil {
			break
		}
		changed = append(changed, name)
		if !disable {
			dev, getErr := g.getDevice(name)
			if getErr != nil {
				err = getErr
				break
			}
			status = dev.Status
		}
		updated = append(updated, map[string]string{"device": name, "status": status})
	}
	// 全部状态先落库；部分写入失败时也须推进已更新设备。
	for _, name := range changed {
		pumped, pumpErr := g.pumpLocked(g.clock.Now().UTC(), name)
		if pumpErr != nil {
			action := "enable"
			if disable {
				action = "disable"
			}
			proto.Log("-", "-", name, "queue pump after "+action+": "+pumpErr.Error())
		}
		granted = append(granted, pumped...)
	}
	g.mu.Unlock()
	g.pushLeaseGrants(granted)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": updated})
}

func handleTokenCreate(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind         string `json:"kind"`
		User         string `json:"user"`
		Resources    string `json:"resources"`
		Capabilities string `json:"capabilities"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Kind != proto.KindAgent && req.Kind != proto.KindAdmin {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "kind must be agent or admin"))
		return
	}
	user := strings.TrimSpace(req.User)
	if req.Kind == proto.KindAgent {
		if user == "" {
			writeErr(w, proto.NewError(proto.BAD_REQUEST, "user required for agent token"))
			return
		}
		if strings.EqualFold(user, "local") {
			writeErr(w, proto.NewError(proto.BAD_REQUEST, "user \"local\" is reserved"))
			return
		}
	}
	caps, err := parseCapabilities(req.Capabilities)
	if err != nil {
		writeErr(w, err)
		return
	}
	plain, rec, err := newToken(req.Kind, user, "")
	if err != nil {
		writeErr(w, err)
		return
	}
	rec.capabilities = caps
	if req.Kind == proto.KindAgent {
		rec.resources, err = parseResourceGrants(req.Resources)
		if err != nil {
			writeErr(w, err)
			return
		}
	}
	if err := g.insertToken(rec); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":           rec.id,
		"kind":         rec.kind,
		"token":        plain,
		"user":         rec.user,
		"capabilities": capabilitiesString(rec.capabilities),
	})
}

func handleTokenList(g *Gateway, _ *identity, w http.ResponseWriter, _ *http.Request) {
	list, err := g.listTokens()
	if err != nil {
		writeErr(w, err)
		return
	}
	if list == nil {
		list = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": list})
}

func handleTokenRevoke(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.ID == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "id required"))
		return
	}
	if err := g.revokeToken(req.ID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": req.ID})
}

func handleTokenGrant(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		TokenID   string   `json:"token_id"`
		Resources []string `json:"resources"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	grants, err := parseExactGrants(req.Resources)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := g.grantExactResources(req.TokenID, grants); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token_id": req.TokenID, "resources": req.Resources})
}

func handleDeviceAdd(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string   `json:"name"`
		Platform string   `json:"platform"`
		Tags     []string `json:"tags"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "name required"))
		return
	}
	platform, tags, err := normalizeDeviceMeta(req.Platform, req.Tags)
	if err != nil {
		writeErr(w, err)
		return
	}
	plain, rec, err := newToken(proto.KindNode, "", req.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := g.insertRegisteredDevice(req.Name, rec, platform, tags); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":     req.Name,
		"platform": platform,
		"tags":     tags,
		"token":    plain,
	})
}

func handleDeviceRetoken(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "name required"))
		return
	}
	plain, rec, err := g.rotateDeviceNodeToken(req.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":  req.Name,
		"token": plain,
		"id":    rec.id,
	})
}

// normalizeDeviceMeta 校验平台与标签：非空值不得含首尾空白、逗号或空白
// 字符（标签逗号分隔存储，空白值无法稳定匹配）；标签去重。
func normalizeDeviceMeta(platform string, tags []string) (string, []string, error) {
	if platform != "" {
		if err := validMetaValue(platform); err != nil {
			return "", nil, proto.NewError(proto.BAD_REQUEST, "invalid platform "+platform+": "+err.Error())
		}
	}
	var out []string
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		if err := validMetaValue(tag); err != nil {
			return "", nil, proto.NewError(proto.BAD_REQUEST, "invalid tag: "+err.Error())
		}
		if seen[tag] {
			continue
		}
		seen[tag] = true
		out = append(out, tag)
	}
	return platform, out, nil
}

func validMetaValue(s string) error {
	if strings.TrimSpace(s) != s {
		return errors.New("leading or trailing whitespace")
	}
	if strings.ContainsAny(s, ", \t\r\n") {
		return errors.New("comma or whitespace not allowed")
	}
	return nil
}
