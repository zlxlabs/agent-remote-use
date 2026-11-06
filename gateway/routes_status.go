package gateway

import "net/http"

func init() { registerRoutes(statusRoutes()...) }

func statusRoutes() []route {
	return []route{
		{method: "GET", path: "/v1/status", kinds: agentOrAdmin, fn: handleStatus},
	}
}

func handleStatus(g *Gateway, _ *identity, w http.ResponseWriter, _ *http.Request) {
	devs, err := g.listDevices()
	if err != nil {
		writeErr(w, err)
		return
	}
	states, err := g.loadResourceStates()
	if err != nil {
		writeErr(w, err)
		return
	}
	byDevice := make(map[string][]map[string]any)
	for _, s := range states {
		byDevice[s.Device] = append(byDevice[s.Device], map[string]any{
			"resource": s.Resource,
			"state":    s.State,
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
