package gateway

import (
	"net/http"
	"strconv"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func handleAdminCallsList(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	for _, name := range []string{"device", "since", "limit"} {
		if values, ok := query[name]; ok && len(values) != 1 {
			writeErr(w, proto.NewError(proto.BAD_REQUEST, name+" must be specified once"))
			return
		}
	}
	limit := 50
	if value, ok := query["limit"]; ok {
		parsed, err := strconv.Atoi(value[0])
		if err != nil || parsed < 1 || parsed > 500 {
			writeErr(w, proto.NewError(proto.BAD_REQUEST, "limit must be between 1 and 500"))
			return
		}
		limit = parsed
	}
	var since int64
	hasSince := false
	if value, ok := query["since"]; ok {
		parsed, err := strconv.ParseInt(value[0], 10, 64)
		if err != nil {
			writeErr(w, proto.NewError(proto.BAD_REQUEST, "since must be unix seconds"))
			return
		}
		since, hasSince = parsed, true
	}
	device := query.Get("device")
	_, hasDevice := query["device"]
	calls, err := g.listAdminCalls(device, hasDevice, since, hasSince, limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"calls": calls})
}
