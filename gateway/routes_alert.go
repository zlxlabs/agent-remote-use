package gateway

import (
	"net/http"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(alertRoutes()...) }

func alertRoutes() []route {
	return []route{{method: http.MethodPost, path: "/v1/admin/alert/test", kinds: adminOnly, fn: handleAlertTest}}
}

func handleAlertTest(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	if err := g.testAlert(r.Context()); err != nil {
		if g.alertURL == "" {
			writeErr(w, proto.NewError(proto.BAD_REQUEST, err.Error()))
			return
		}
		writeErr(w, proto.NewError(proto.INTERNAL, err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
