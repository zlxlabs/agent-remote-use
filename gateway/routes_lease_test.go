package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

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

func TestLeaseExtendResourceWhitelist(t *testing.T) {
	const desktop = "desktop:agent-desktop"
	for _, tc := range []struct {
		name     string
		grants   []string
		wantHTTP int
		wantRows []string
	}{
		{"echo only", []string{"mac1:echo"}, http.StatusUnauthorized, []string{"echo"}},
		{"echo and desktop", []string{"mac1:echo", "mac1:" + desktop}, http.StatusOK, []string{desktop, "echo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo", desktop: "desktop"})
			frames := startFramePump(t, node)
			bearer := h.createAgent(t, tc.grants...)
			handler := h.g.Handler()
			post := func(path string, payload any, status int) []byte {
				t.Helper()
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+bearer)
				req.Header.Set("Content-Type", "application/json")
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				if res.Code != status {
					t.Fatalf("POST %s status=%d want=%d: %s", path, res.Code, status, res.Body)
				}
				return res.Body.Bytes()
			}
			if tc.wantHTTP == http.StatusUnauthorized {
				raw := post("/v1/leases", map[string]any{"device": "mac1", "resource": desktop, "holder": "t"}, tc.wantHTTP)
				if code := errCode(t, raw); code != proto.UNAUTHORIZED {
					t.Fatalf("acquire error=%s want UNAUTHORIZED", code)
				}
			}
			acquired := post("/v1/leases", map[string]any{"device": "mac1", "resource": "echo", "holder": "t", "ttl_seconds": 600}, http.StatusOK)
			handle := leaseIDFrom(t, acquired)
			lid := leaseRawID(handle)
			var before struct {
				ExpiresAt int64 `json:"expires_at"`
			}
			if err := json.Unmarshal(acquired, &before); err != nil || before.ExpiresAt == 0 {
				t.Fatalf("acquire expiry=%d err=%v", before.ExpiresAt, err)
			}
			grant := frames.readFrame(t, "initial grant")
			if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" || grant.Lease == nil || grant.Lease.ID != lid || !slices.Equal(grant.Lease.Resources, []string{"echo"}) {
				t.Fatalf("initial grant=%+v lease=%+v", grant, grant.Lease)
			}

			raw := post("/v1/leases/extend", map[string]any{"lease_id": handle, "add_resources": []string{desktop}, "ttl_seconds": 30}, tc.wantHTTP)
			var resources string
			var expiresAt int64
			if err := h.g.db.QueryRow(`SELECT expires_at, (SELECT group_concat(resource, ',') FROM
				(SELECT resource FROM lease_resources WHERE lease_id = leases.id ORDER BY resource))
				FROM leases WHERE id = ?`, lid).Scan(&expiresAt, &resources); err != nil {
				t.Fatal(err)
			}
			if want := strings.Join(tc.wantRows, ","); resources != want {
				t.Fatalf("lease_resources=%q want %q", resources, want)
			}
			if tc.wantHTTP == http.StatusUnauthorized {
				if code := errCode(t, raw); code != proto.UNAUTHORIZED || expiresAt != before.ExpiresAt {
					t.Fatalf("extend error=%s expiry=%d want UNAUTHORIZED and unchanged expiry=%d", code, expiresAt, before.ExpiresAt)
				}
				// Handler 已返回；Pong 之前的帧一定已由读泵交付，无需等待固定窗口。
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := node.conn.Ping(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case msg, ok := <-frames.frames:
					t.Fatalf("denied extend sent a frame or closed the connection: frame=%+v open=%v", msg, ok)
				default:
				}
				return
			}
			updated := frames.readFrame(t, "extended grant")
			if updated.Type != proto.WSLeaseUpdate || updated.Op != "grant" || updated.Lease == nil || updated.Lease.ID != lid {
				t.Fatalf("extended grant=%+v lease=%+v", updated, updated.Lease)
			}
			got := slices.Clone(updated.Lease.Resources)
			slices.Sort(got)
			if !slices.Equal(got, tc.wantRows) {
				t.Fatalf("extended frame resources=%v want %v", got, tc.wantRows)
			}
		})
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
