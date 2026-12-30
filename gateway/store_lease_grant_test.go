package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestQueuedGrantRechecksResourceWhitelist(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	const desktop = "desktop:agent-desktop"
	h.addDevice(t, "mac1")
	h.declareResources(t, "mac1", "echo", desktop)
	setOnline(t, h, "mac1")
	bearer := h.createAgent(t, "mac1:echo", "mac1:"+desktop)
	id, err := h.g.lookupToken(bearer)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟候选已冻结、授予前白名单变化；不依赖排队 goroutine 的调度。
	g := h.g
	now := g.clock.Now().UTC()
	entry := &queueEntry{
		leaseID: mustLeaseID(t), devices: []string{"mac1"}, tokenID: id.tokenID, wants: []string{"echo", desktop},
		ttl: time.Minute, deadline: now.Add(time.Minute), ch: make(chan queueResult, 1),
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.enqueueLocked(entry)
	if _, err := g.db.Exec(`DELETE FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?`, id.tokenID, "mac1", desktop); err != nil {
		t.Fatal(err)
	}
	granted, err := g.pumpLocked(now, "mac1")
	if err != nil || len(granted) != 0 {
		t.Fatalf("queue granted %d leases, want 0; pump error=%v", len(granted), err)
	}
	select {
	case result := <-entry.ch:
		if result.l != nil || !proto.Is(result.err, proto.UNAUTHORIZED) {
			t.Fatalf("queue result lease=%v error=%v, want UNAUTHORIZED", result.l != nil, result.err)
		}
	default:
		t.Fatal("denied queue entry did not receive a terminal result")
	}
	var leases, resources int
	if err := g.db.QueryRow(`SELECT (SELECT count(*) FROM leases), (SELECT count(*) FROM lease_resources)`).Scan(&leases, &resources); err != nil {
		t.Fatal(err)
	}
	if leases != 0 || resources != 0 {
		t.Fatalf("denied grant persisted %d leases and %d resources, want none", leases, resources)
	}
}

func TestQueuedLeaseDeniedAfterPublicTokenRevoke(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo"})
	frames := startFramePump(t, node)
	holder := h.createAgent(t, "mac1:echo")
	waiting := h.createAgent(t, "mac1:echo")
	id, err := h.g.lookupToken(waiting)
	if err != nil {
		t.Fatal(err)
	}
	handle := leaseIDFrom(t, acquireBody(t, h, holder, map[string]any{
		"device": "mac1", "resource": "echo", "ttl_seconds": 300,
	}, http.StatusOK))
	leaseID := leaseRawID(handle)
	if grant := frames.readFrame(t, "holder grant"); grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" || grant.Lease == nil || grant.Lease.ID != leaseID {
		t.Fatalf("initial frame=%+v lease=%+v, want holder grant", grant, grant.Lease)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	waiterID, waiterSecret, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	waiterBody, err := json.Marshal(map[string]any{
		"device": "mac1", "resource": "echo", "holder": "waiting", "wait_seconds": 30,
		"lease_id": waiterID, "holder_key_hash": proto.HashLeaseSecret(waiterSecret),
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/leases",
		bytes.NewReader(waiterBody))
	req.Header.Set("Authorization", "Bearer "+waiting)
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.g.Handler().ServeHTTP(res, req)
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, "authenticated waiter has entered the queue", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1 && h.g.queue[0].tokenID == id.tokenID
	})

	h.do(t, h.admin, http.MethodPost, "/v1/admin/tokens/revoke", map[string]string{"id": id.tokenID}, http.StatusOK)
	var revoked bool
	var grants int
	if err := h.g.db.QueryRow(`SELECT revoked_at IS NOT NULL,
		(SELECT count(*) FROM token_resources WHERE token_id = tokens.id AND device = 'mac1' AND resource = 'echo')
		FROM tokens WHERE id = ?`, id.tokenID).Scan(&revoked, &grants); err != nil {
		t.Fatal(err)
	}
	if !revoked || grants != 1 {
		t.Fatalf("after public revoke: revoked=%v grant rows=%d, want revoked with grant still present", revoked, grants)
	}

	h.do(t, holder, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
	if release := frames.readFrame(t, "holder release"); release.Type != proto.WSLeaseUpdate || release.Op != "release" {
		t.Fatalf("frame=%+v, want holder release", release)
	}
	reclaim := frames.readFrame(t, "holder reclaim")
	if reclaim.Type != proto.WSReclaim || reclaim.LeaseID != leaseID || reclaim.ReclaimID == "" {
		t.Fatalf("frame=%+v, want reclaim for released lease", reclaim)
	}
	// 用实际下发帧回显回收 ID，直接同步执行 readLoop 平时异步调用的消费函数，
	// 确保后续 Ping 不会先于队列尝试授予；所有可能的授予帧仍经真实连接。
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: reclaim.Reason, LeaseID: leaseID, Device: "mac1",
		Status: proto.ReclaimOK, ReclaimID: reclaim.ReclaimID, ResourceVerdicts: readyVerdicts(1, reclaim.LeaseResources...),
	})
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("queued request did not finish after release: %v", ctx.Err())
	}
	if res.Code != http.StatusUnauthorized || errCode(t, res.Body.Bytes()) != proto.UNAUTHORIZED {
		t.Errorf("queued request status=%d body=%s, want 401 UNAUTHORIZED", res.Code, res.Body)
	}
	var leases, resources int
	if err := h.g.db.QueryRow(`SELECT (SELECT count(*) FROM leases WHERE id <> ?),
		(SELECT count(*) FROM lease_resources WHERE lease_id <> ?)`, leaseID, leaseID).Scan(&leases, &resources); err != nil {
		t.Fatal(err)
	}
	if leases != 0 || resources != 0 {
		t.Errorf("revoked waiter wrote %d new leases and %d new resource rows, want none", leases, resources)
	}
	if err := node.conn.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case msg, ok := <-frames.frames:
		t.Fatalf("revoked waiter caused a frame or closed the connection: frame=%+v open=%v", msg, ok)
	default:
	}
}
