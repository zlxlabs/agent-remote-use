package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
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
				// #494：acquire 请求带前置句柄字段，成功响应补 lease（客户端行为）。
				handle := ""
				if path == "/v1/leases" {
					m, ok := payload.(map[string]any)
					if !ok {
						t.Fatalf("acquire payload must be map[string]any, got %T", payload)
					}
					id, secret, err := proto.NewLeaseHandle()
					if err != nil {
						t.Fatal(err)
					}
					m["lease_id"] = id
					m["holder_key_hash"] = proto.HashLeaseSecret(secret)
					handle = id + "." + secret
				}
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
				if handle != "" && status == http.StatusOK {
					var out map[string]any
					if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
						t.Fatalf("acquire response not JSON: %s", res.Body.String())
					}
					out["lease"] = handle
					b, err := json.Marshal(out)
					if err != nil {
						t.Fatal(err)
					}
					return b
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

func TestExtendRejectsDesktopConflictingWithOtherLease(t *testing.T) {
	h := startGateway(t)
	const browser, desktop = "browser:webbridge:p1", lease.ResourceDesktop
	dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{browser: "webbridge", "echo": "echo", desktop: "desktop"})
	a, b := h.createAgent(t, "mac1:"+browser), h.createAgent(t, "mac1:echo", "mac1:"+desktop)
	blocker := leaseRawID(leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": browser}, http.StatusOK)))
	before := acquireBody(t, h, b, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK)
	handle := leaseIDFrom(t, before)
	raw := h.do(t, b, http.MethodPost, "/v1/leases/extend", map[string]any{
		"lease_id": handle, "add_resources": []string{desktop}, "ttl_seconds": 30,
	}, http.StatusConflict)
	if errCode(t, raw) != proto.BUSY || !strings.Contains(string(raw), "held by lease "+blocker) {
		t.Fatalf("extend must reject cross-resource desktop conflict in the logic layer: %s", raw)
	}
	after := h.do(t, b, http.MethodGet, "/v1/leases/"+handle, nil, http.StatusOK)
	var original, unchanged map[string]json.RawMessage
	if err := json.Unmarshal(before, &original); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(after, &unchanged); err != nil || !bytes.Equal(original["expires_at"], unchanged["expires_at"]) ||
		!slices.Equal(resourcesFrom(t, after), []string{"echo"}) {
		t.Fatalf("rejected extend changed the lease: before=%s after=%s err=%v", before, after, err)
	}
}

func TestPartialReleaseCanResumeAfterFailedReclaimStart(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo", "fs": "fs"})
	a := h.createAgent(t, "mac1:echo", "mac1:fs")
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{"echo", "fs"}}, http.StatusOK))
	id := leaseRawID(handle)
	node.readFrame(t, "original grant")
	if _, err := h.g.db.Exec(`CREATE TRIGGER abort_partial_drain BEFORE INSERT ON resource_states
		WHEN NEW.state = 'draining' BEGIN SELECT RAISE(ABORT, 'partial drain denied'); END`); err != nil {
		t.Fatal(err)
	}
	first := clock.Now().Unix()
	request := map[string]string{"lease_id": handle, "resource": "echo"}
	for range 2 {
		raw := h.do(t, a, http.MethodPost, "/v1/leases/release", request, http.StatusInternalServerError)
		if !strings.Contains(string(raw), "partial drain denied") {
			t.Fatalf("want actual reclaim start failure: %s", raw)
		}
		node.readFrame(t, "partial release update")
		assertOccupancy(t, h.g.db, id, "echo", false, true)
		clock.Add(time.Second)
	}
	if _, err := h.g.db.Exec(`DROP TRIGGER abort_partial_drain`); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, a, http.MethodPost, "/v1/leases/release", request, http.StatusOK)
	if !slices.Equal(resourcesFrom(t, raw), []string{lease.ResourceFS}) {
		t.Fatalf("the sibling must remain held: %s", raw)
	}
	node.readFrame(t, "partial release update")
	order := node.readFrame(t, "restarted partial reclaim")
	if order.Type != proto.WSReclaim || order.LeaseID != id || order.Reason != proto.ReclaimRelease ||
		!slices.Equal(order.Resources, []string{"echo"}) || order.ReclaimID == "" {
		t.Fatalf("partial reclaim=%+v", order)
	}
	assertOccupancy(t, h.g.db, id, "echo", false, true)
	var stored int64
	if err := h.g.db.QueryRow(`SELECT holder_released_at FROM lease_resources WHERE lease_id = ? AND resource = 'echo'`, id).Scan(&stored); err != nil || stored != first {
		t.Fatalf("first release timestamp changed: stored=%d want=%d err=%v", stored, first, err)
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

// extend 重加本租约已回收完成的资源（#449 A2）：重激活已释放行而非撞主键，
// 响应 resources 无重复，行上失败终态字段一并清空。
func TestExtendReactivatesReclaimedResource(t *testing.T) {
	h := startGateway(t)
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo", lease.ResourceFS: "fs"})
	a := h.createAgent(t, "mac1:echo", "mac1:"+lease.ResourceFS)
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resources": []string{"echo", lease.ResourceFS},
	}, http.StatusOK))
	id := leaseRawID(handle)
	node.readFrame(t, "original grant")

	// 部分归还 fs 并回收完成。
	h.do(t, a, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle, "resource": lease.ResourceFS}, http.StatusOK)
	node.readFrame(t, "partial release update")
	order := node.readFrame(t, "partial reclaim")
	if order.Type != proto.WSReclaim || !slices.Equal(order.Resources, []string{lease.ResourceFS}) {
		t.Fatalf("partial reclaim=%+v", order)
	}
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: id,
		Op: order.Reason, Status: proto.ReclaimOK, ReclaimID: order.ReclaimID, Resources: order.Resources})
	waitFor(t, "fs occupancy released", func() bool {
		var released bool
		return h.g.db.QueryRow(`SELECT released_at IS NOT NULL FROM lease_resources
			WHERE lease_id = ? AND resource = ?`, id, lease.ResourceFS).Scan(&released) == nil && released
	})

	// extend 重加 fs：200 且 resources 无重复，库里恰好一行、已重持且干净。
	ext := h.do(t, a, http.MethodPost, "/v1/leases/extend", map[string]any{
		"lease_id": handle, "add_resources": []string{lease.ResourceFS},
	}, http.StatusOK)
	got := resourcesFrom(t, ext)
	slices.Sort(got)
	if !slices.Equal(got, []string{"echo", lease.ResourceFS}) {
		t.Fatalf("extend resources=%v, want [echo fs] without duplicates", got)
	}
	var rows int
	if err := h.g.db.QueryRow(`SELECT COUNT(*) FROM lease_resources WHERE lease_id = ? AND resource = ?`,
		id, lease.ResourceFS).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("fs rows=%d err=%v, want exactly one reactivated row", rows, err)
	}
	var holderReleased, released bool
	var failed sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT holder_released_at IS NULL, released_at IS NULL, reclaim_failed_at
		FROM lease_resources WHERE lease_id = ? AND resource = ?`, id, lease.ResourceFS).Scan(&holderReleased, &released, &failed); err != nil {
		t.Fatal(err)
	}
	if !holderReleased || !released || failed.Valid {
		t.Fatalf("reactivated row must be re-held and clean: holder_released=%v released=%v failed=%v", holderReleased, released, failed)
	}
}

// extend 重加已被他租约占用的独占资源：BUSY 且申请原子回滚（#449 A2）。
// 租约靠仍持有的 fs 保持存活：整租已释放的租约走 LEASE_EXPIRED，到不了
// 资源互斥检查。
func TestExtendBusyWhenResourceOccupiedByOtherLease(t *testing.T) {
	h := startGateway(t)
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo", lease.ResourceFS: "fs"})
	a := h.createAgent(t, "mac1:echo", "mac1:"+lease.ResourceFS)
	b := h.createAgent(t, "mac1:echo")
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resources": []string{"echo", lease.ResourceFS},
	}, http.StatusOK))
	id := leaseRawID(handle)
	node.readFrame(t, "a grant")

	// 部分归还 echo 并回收完成，租约靠 fs 保持存活。
	h.do(t, a, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle, "resource": "echo"}, http.StatusOK)
	node.readFrame(t, "a partial release update")
	order := node.readFrame(t, "a partial reclaim")
	if order.Type != proto.WSReclaim || !slices.Equal(order.Resources, []string{"echo"}) || order.ReclaimID == "" {
		t.Fatalf("partial reclaim=%+v", order)
	}
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: id,
		Op: order.Reason, Status: proto.ReclaimOK, ReclaimID: order.ReclaimID, Resources: order.Resources})
	waitFor(t, "a echo occupancy released", func() bool {
		var released bool
		return h.g.db.QueryRow(`SELECT released_at IS NOT NULL FROM lease_resources
			WHERE lease_id = ? AND resource = 'echo'`, id).Scan(&released) == nil && released
	})

	// 他租约占用 echo 后，a 的 extend 必须 BUSY。
	leaseIDFrom(t, acquireBody(t, h, b, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	node.readFrame(t, "b grant")
	var expiry int64
	if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, id).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, a, http.MethodPost, "/v1/leases/extend", map[string]any{
		"lease_id": handle, "add_resources": []string{"echo"}, "ttl_seconds": 30,
	}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("extend occupied resource want BUSY got %s (%s)", code, raw)
	}
	var rows int
	var released bool
	if err := h.g.db.QueryRow(`SELECT COUNT(*), released_at IS NOT NULL FROM lease_resources
		WHERE lease_id = ? AND resource = 'echo'`, id).Scan(&rows, &released); err != nil || rows != 1 || !released {
		t.Fatalf("busy extend must leave the released row intact: rows=%d released=%v err=%v", rows, released, err)
	}
	var after int64
	if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, id).Scan(&after); err != nil || after != expiry {
		t.Fatalf("busy extend must not change expiry: before=%d after=%d err=%v", expiry, after, err)
	}
}

// wait-queue-grant-on-disconnect（#494）：排队请求断开时若租约已在断开与
// 出队之间被授予（pumpLocked 先出队再投递），waitForQueue 必须排空 entry.ch
// 并留 LEASE-GRANTED-BEFORE-DISCONNECT 可 grep 日志；句柄在调用方手里
// （前置生成），租约可凭句柄 GET/release，不得静默变孤儿。
// 同步方式：goroutine 持锁完成 insertLease+出队后才放主线程进 waitForQueue，
// select 时 ch 必空、Done 已就绪 → 必走 Done 分支；dequeueLocked 必返回
// false。改坏 Done 分支的返回值检查或排空逻辑，日志永不出现，重试穷尽后红。
func TestWaitForQueueDrainsGrantedOnDisconnect(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	h.declareResources(t, "mac1", "echo")
	token := h.createAgent(t, "mac1:echo")
	id, err := h.g.lookupToken(token)
	if err != nil {
		t.Fatal(err)
	}

	logBuf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(logBuf)
	defer log.SetOutput(prev)

	hit := false
	var prevID string
	for attempt := 0; attempt < 40 && !hit; attempt++ {
		// 清掉上一轮插入的租约行：echo 的活跃行有唯一索引，残留会让本轮
		// insertLease 失败并把断言变成假失败。
		if prevID != "" {
			if _, err := h.g.db.Exec(`DELETE FROM lease_resources WHERE lease_id = ?`, prevID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.g.db.Exec(`DELETE FROM leases WHERE id = ?`, prevID); err != nil {
				t.Fatal(err)
			}
		}
		handleID, secret, err := proto.NewLeaseHandle()
		if err != nil {
			t.Fatal(err)
		}
		prevID = handleID
		l := lease.Acquire(h.g.clock.Now().UTC(), handleID, "mac1", id.tokenID, []string{"echo"}, time.Minute)
		l.HolderKeyHash = proto.HashLeaseSecret(secret)
		l.HolderLabel = "t"
		entry := &queueEntry{
			leaseID: handleID, device: "mac1", tokenID: id.tokenID, wants: []string{"echo"},
			ttl: time.Minute, ch: make(chan queueResult, 1), holderKeyHash: l.HolderKeyHash, holderLabel: "t",
		}
		h.g.mu.Lock()
		h.g.enqueueLocked(entry)
		h.g.mu.Unlock()

		// 模拟 pumpLocked 授予：插入租约（持锁）→ 出队 → 放行主线程 → 投递。
		// 失败路径同样放行并投递空结果，主线程永不悬挂。
		ack := make(chan struct{})
		go func() {
			h.g.mu.Lock()
			insertErr := h.g.insertLease(l)
			h.g.dequeueLocked(entry)
			close(ack) // 持锁放行：主线程进 select 时 ch 必空、锁必被占
			h.g.mu.Unlock()
			if insertErr != nil {
				t.Errorf("insertLease: %v", insertErr)
				entry.ch <- queueResult{err: insertErr}
				return
			}
			entry.ch <- queueResult{l: l}
		}()
		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1/leases", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		cancel()
		<-ack
		waitForQueue(h.g, rec, req, entry, time.Minute)
		cancel()

		if !strings.Contains(logBuf.String(), "lease granted before client disconnect") {
			continue // select 随机选中 ch 分支的极小概率轮次，重试
		}
		hit = true
		// 调用方凭前置句柄认领租约：GET 与 release 都成功。
		handle := handleID + "." + secret
		h.do(t, token, "GET", "/v1/leases/"+handle, nil, http.StatusOK)
		h.do(t, token, "POST", "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
	}
	if !hit {
		t.Fatalf("disconnect branch never observed the granted lease (log=%q)", logBuf.String())
	}
}
