package gateway

import (
	"net/http"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(adminRoutes()...) }

func adminRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/admin/tokens", kinds: adminOnly, fn: handleTokenCreate},
		{method: "GET", path: "/v1/admin/tokens", kinds: adminOnly, fn: handleTokenList},
		{method: "POST", path: "/v1/admin/tokens/revoke", kinds: adminOnly, fn: handleTokenRevoke},
		{method: "POST", path: "/v1/admin/devices", kinds: adminOnly, fn: handleDeviceAdd},
	}
}

func handleTokenCreate(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind      string `json:"kind"`
		User      string `json:"user"`
		Resources string `json:"resources"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Kind != proto.KindAgent && req.Kind != proto.KindAdmin {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "kind must be agent or admin"))
		return
	}
	plain, rec, err := newToken(req.Kind, req.User, "")
	if err != nil {
		writeErr(w, err)
		return
	}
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
		"id":    rec.id,
		"kind":  rec.kind,
		"token": plain,
		"user":  rec.user,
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
