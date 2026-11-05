package gateway

import (
	"net/http"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(leaseRoutes()...) }

func leaseRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/leases", kinds: agentOnly, fn: handleLeaseAcquire},
		{method: "POST", path: "/v1/leases/release", kinds: agentOnly, fn: handleLeaseRelease},
		{method: "GET", path: "/v1/leases/{id}", kinds: agentOrAdmin, fn: handleLeaseGet},
	}
}

func leaseJSON(l *lease.Lease) map[string]any {
	m := map[string]any{
		"lease_id":    l.ID,
		"device":      l.Device,
		"resource":    l.Resource,
		"ttl_seconds": int64(l.TTL / time.Second),
		"created_at":  l.CreatedAt.Unix(),
		"expires_at":  l.ExpiresAt.Unix(),
	}
	if l.ReleasedAt != nil {
		m["released_at"] = l.ReleasedAt.Unix()
	}
	return m
}

func handleLeaseAcquire(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Device     string `json:"device"`
		Resource   string `json:"resource"`
		TTLSeconds int64  `json:"ttl_seconds"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	allowed, err := g.hasResourceGrant(id.tokenID, req.Device, req.Resource)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !allowed {
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "resource is not in token whitelist"))
		return
	}
	if _, err := g.getDevice(req.Device); err != nil {
		writeErr(w, err)
		return
	}
	g.mu.Lock()
	active, err := g.loadActiveLeases()
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	lid, err := proto.NewID("l_")
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	l, err := lease.Acquire(g.clock.Now().UTC(), lid, active, req.Device, req.Resource, id.tokenID, ttl)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if err := g.insertLease(l); err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	sess := g.conns[l.Device]
	g.mu.Unlock()
	if sess != nil {
		g.pushLeaseTo(sess, l, "grant")
	}
	writeJSON(w, http.StatusOK, leaseJSON(l))
}

func handleLeaseRelease(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		LeaseID string `json:"lease_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	g.mu.Lock()
	l, err := g.getLease(req.LeaseID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if id.kind == proto.KindAgent && l.HolderTokenID != id.tokenID {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "lease not held by this token"))
		return
	}
	out, err := lease.Release(g.clock.Now().UTC(), l)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	var sess *wsSession
	if l.ReleasedAt == nil {
		if err := g.saveReleased(out); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		sess = g.conns[out.Device]
	}
	g.mu.Unlock()
	if sess != nil {
		g.pushLeaseTo(sess, out, "release")
	}
	writeJSON(w, http.StatusOK, leaseJSON(out))
}

func handleLeaseGet(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	l, err := g.getLease(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if id.kind == proto.KindAgent && l.HolderTokenID != id.tokenID {
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "lease not held by this token"))
		return
	}
	writeJSON(w, http.StatusOK, leaseJSON(l))
}
