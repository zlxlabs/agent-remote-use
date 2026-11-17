package gateway

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestExtendRenewKeepBaselineTTL(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	a := h.createAgent(t, "mac1:echo")
	raw := acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 120}, http.StatusOK)
	lid := leaseIDFrom(t, raw)
	var acquired struct {
		TTL int64 `json:"ttl_seconds"`
	}
	if err := json.Unmarshal(raw, &acquired); err != nil {
		t.Fatal(err)
	}
	if acquired.TTL != 120 {
		t.Fatalf("acquire ttl=%d", acquired.TTL)
	}

	ext := h.do(t, a, "POST", "/v1/leases/extend", map[string]any{"lease_id": lid, "ttl_seconds": 30}, http.StatusOK)
	var afterExt struct {
		TTL       int64 `json:"ttl_seconds"`
		ExpiresAt int64 `json:"expires_at"`
	}
	if err := json.Unmarshal(ext, &afterExt); err != nil {
		t.Fatal(err)
	}
	if afterExt.TTL != 120 {
		t.Fatalf("extend rewrote ttl=%d", afterExt.TTL)
	}
	now := h.g.clock.Now().Unix()
	if afterExt.ExpiresAt <= now || afterExt.ExpiresAt > now+31 {
		t.Fatalf("extend expires_at=%d now=%d want ~30s", afterExt.ExpiresAt, now)
	}
	var dbTTL int64
	if err := h.g.db.QueryRow(`SELECT ttl_seconds FROM leases WHERE id = ?`, leaseRawID(lid)).Scan(&dbTTL); err != nil {
		t.Fatal(err)
	}
	if dbTTL != 120 {
		t.Fatalf("db ttl_seconds=%d after extend", dbTTL)
	}

	h.do(t, a, "POST", "/v1/calls", map[string]any{
		"call_id": "c_after_short_extend", "lease_id": lid, "resource": "echo", "tool": "echo",
		"params": json.RawMessage(`{"m":"x"}`),
	}, http.StatusOK)
	got := h.do(t, a, "GET", "/v1/leases/"+lid, nil, http.StatusOK)
	var afterCall struct {
		TTL       int64 `json:"ttl_seconds"`
		ExpiresAt int64 `json:"expires_at"`
	}
	if err := json.Unmarshal(got, &afterCall); err != nil {
		t.Fatal(err)
	}
	if afterCall.TTL != 120 {
		t.Fatalf("call rewrote ttl=%d", afterCall.TTL)
	}
	now = h.g.clock.Now().Unix()
	if afterCall.ExpiresAt < now+90 {
		t.Fatalf("call renew expires_at=%d now=%d want ~120s (lease ttl)", afterCall.ExpiresAt, now)
	}

	ren := h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": lid, "ttl_seconds": 10}, http.StatusOK)
	var afterRen struct {
		TTL       int64 `json:"ttl_seconds"`
		ExpiresAt int64 `json:"expires_at"`
	}
	if err := json.Unmarshal(ren, &afterRen); err != nil {
		t.Fatal(err)
	}
	if afterRen.TTL != 120 {
		t.Fatalf("renew rewrote ttl=%d", afterRen.TTL)
	}
}

func TestExpiredLeaseRenewLEASE_EXPIRED(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	lid := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	if _, err := h.g.db.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`, h.g.clock.Now().Unix()-10, leaseRawID(lid)); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": lid}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.LEASE_EXPIRED {
		t.Fatalf("expired renew want LEASE_EXPIRED got %s (%s)", code, raw)
	}
}
