package gateway

import (
	"net/http"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type route struct {
	method string
	path   string
	kinds  []string
	fn     func(*Gateway, *identity, http.ResponseWriter, *http.Request)
}

func allRoutes() []route {
	var rs []route
	rs = append(rs, adminRoutes()...)
	rs = append(rs, leaseRoutes()...)
	rs = append(rs, callRoutes()...)
	rs = append(rs, statusRoutes()...)
	return rs
}

func mount(g *Gateway, mux *http.ServeMux) {
	for _, r := range allRoutes() {
		r := r
		mux.HandleFunc(r.method+" "+r.path, func(w http.ResponseWriter, req *http.Request) {
			id, err := g.authenticate(req, r.kinds)
			if err != nil {
				writeErr(w, err)
				return
			}
			r.fn(g, id, w, req)
		})
	}
}

func require(kinds ...string) []string { return kinds }

var (
	adminOnly    = require(proto.KindAdmin)
	agentOnly    = require(proto.KindAgent)
	agentOrAdmin = require(proto.KindAgent, proto.KindAdmin)
)
