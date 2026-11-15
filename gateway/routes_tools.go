package gateway

import (
	"net/http"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerRoutes(route{method: "GET", path: "/v1/tools", kinds: agentOnly, fn: handleDeviceTools})
}

func handleDeviceTools(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	device, resource := q.Get("device"), q.Get("resource")
	if device == "" || resource == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "device and resource required"))
		return
	}
	allowed, err := g.hasResourceGrant(id.tokenID, device, resource)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !allowed {
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "resource is not in token whitelist"))
		return
	}
	decl, ok := g.declarationFor(device, resource)
	if !ok {
		writeErr(w, proto.NewError(proto.NOT_FOUND, "resource adapter not found"))
		return
	}
	tools := make([]map[string]any, 0, len(decl.Actions))
	for _, action := range decl.Actions {
		tools = append(tools, map[string]any{
			"name":         action.Name,
			"description":  action.Description,
			"input_schema": action.InputSchema,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"device": device, "resource": resource, "adapter": decl.Name, "tools": tools})
}
