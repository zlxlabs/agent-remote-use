package gateway

import (
	"net/http"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(adminRoutes()...) }

func adminRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/admin/tokens", kinds: adminOnly, fn: handleTokenCreate},
		{method: "GET", path: "/v1/admin/tokens", kinds: adminOnly, fn: handleTokenList},
		{method: "POST", path: "/v1/admin/tokens/revoke", kinds: adminOnly, fn: handleTokenRevoke},
		{method: "POST", path: "/v1/admin/devices", kinds: adminOnly, fn: handleDeviceAdd},
		{method: "POST", path: "/v1/admin/leases/revoke", kinds: adminOnly, fn: handleLeaseRevoke},
		{method: "POST", path: "/v1/admin/devices/clear", kinds: adminOnly, fn: handleDeviceClear},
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
		if err := g.saveReleased(out); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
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
	online = dev.Status == proto.DeviceOnline
	if online {
		g.startReclaim(l, proto.ReclaimRevoke, nil)
	}
	writeJSON(w, http.StatusOK, leaseJSON(l))
}

// handleDeviceClear 解除隔离（aru admin device clear）：重跑失败的回收步骤
// 与健康检查，全部通过才放回可用；离线设备跳过并列出。
func handleDeviceClear(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		All  bool   `json:"all"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if !req.All && req.Name == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "name or all required"))
		return
	}
	var names []string
	if req.All {
		devs, err := g.listDevices()
		if err != nil {
			writeErr(w, err)
			return
		}
		for _, d := range devs {
			names = append(names, d.Name)
		}
	} else {
		names = []string{req.Name}
	}
	cleared := []map[string]any{}
	skipped := []map[string]any{}
	for _, name := range names {
		targets, online, err := g.clearTargetsForDevice(name)
		if err != nil {
			writeErr(w, err)
			return
		}
		if !online {
			// 离线设备无法重跑清理与健康检查，跳过并列出（设计），
			// 无论其是否有隔离中的资源。
			skipped = append(skipped, map[string]any{"device": name, "reason": "offline"})
			continue
		}
		res := make([]string, len(targets))
		for i, t := range targets {
			res[i] = t.resource
		}
		if len(targets) > 0 {
			g.dispatchClear(name, targets)
		}
		cleared = append(cleared, map[string]any{"device": name, "resources": res})
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleared": cleared, "skipped": skipped})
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
	caps, err := parseCapabilities(req.Capabilities)
	if err != nil {
		writeErr(w, err)
		return
	}
	plain, rec, err := newToken(req.Kind, req.User, "")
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

func handleDeviceAdd(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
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
	plain, rec, err := newToken(proto.KindNode, "", req.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := g.insertToken(rec); err != nil {
		writeErr(w, err)
		return
	}
	if err := g.insertDevice(req.Name, rec.id); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":  req.Name,
		"token": plain,
	})
}
