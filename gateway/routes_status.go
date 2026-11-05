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
	list := make([]map[string]any, 0, len(devs))
	for _, d := range devs {
		item := map[string]any{
			"name":             d.Name,
			"status":           d.Status,
			"protocol_version": d.ProtocolVersion,
			"boot_id":          d.BootID,
		}
		if d.LastSeen.Valid {
			item["last_seen"] = d.LastSeen.Int64
		}
		list = append(list, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": list})
}
