package gateway

import (
	"encoding/json"
	"net/http"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(callRoutes()...) }

func callRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/calls", kinds: agentOnly, fn: handleCall},
	}
}

func handleCall(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		CallID   string          `json:"call_id"`
		LeaseID  string          `json:"lease_id"`
		Resource string          `json:"resource"`
		Tool     string          `json:"tool"`
		Params   json.RawMessage `json:"params"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.CallID == "" || req.LeaseID == "" || req.Resource == "" || req.Tool == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "call_id, lease_id, resource, tool required"))
		return
	}
	if !g.knownAction(req.Resource, req.Tool) {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "unknown tool"))
		return
	}
	resp, err := g.dispatchCall(r.Context(), id, req.CallID, req.LeaseID, req.Resource, req.Tool, req.Params)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
