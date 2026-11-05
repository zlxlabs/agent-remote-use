package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// manualClock 用于停机顺延的接线测试。
type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func errCode(t *testing.T, raw []byte) string {
	t.Helper()
	var pe proto.Error
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatalf("body not an error: %s", raw)
	}
	return pe.Code
}

func setOnline(t *testing.T, h *harness, name string) {
	t.Helper()
	if err := h.g.setDeviceStatus(name, proto.DeviceOnline, "1", "boot_test"); err != nil {
		t.Fatal(err)
	}
}

func startNode(t *testing.T, h *harness, name string) context.CancelFunc {
	t.Helper()
	nodeTok := h.addDevice(t, name)
	return runNode(t, h, name, nodeTok)
}

// runNode 用已有节点令牌启动节点进程，返回停止函数。
func runNode(t *testing.T, h *harness, name, nodeTok string) context.CancelFunc {
	t.Helper()
	connected := make(chan struct{}, 4)
	n, err := node.New(node.Config{
		GatewayURL: h.url,
		Token:      nodeTok,
		Device:     name,
		Adapters:   map[string]node.Invoker{"echo": &echo.Adapter{}},
		Connected:  connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = n.Run(ctx) }()
	t.Cleanup(cancel)
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not connect")
	}
	return cancel
}

func waitFor(t *testing.T, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("never: %s", desc)
}

func acquireBody(t *testing.T, h *harness, token string, body map[string]any, wantStatus int) []byte {
	t.Helper()
	return h.do(t, token, "POST", "/v1/leases", body, wantStatus)
}

// postAcquire 发起带 --wait 语义的长连接申请，返回响应体；供后台 goroutine 使用。
func postAcquire(t *testing.T, url, token string, body map[string]any) []byte {
	t.Helper()
	reqBody, err := json.Marshal(body)
	if err != nil {
		return []byte(err.Error())
	}
	req, err := http.NewRequest("POST", url+"/v1/leases", bytes.NewReader(reqBody))
	if err != nil {
		return []byte(err.Error())
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return []byte(err.Error())
	}
	defer resp.Body.Close()
	buf := &bytes.Buffer{}
	_, _ = buf.ReadFrom(resp.Body)
	return buf.Bytes()
}

func leaseIDFrom(t *testing.T, raw []byte) string {
	t.Helper()
	var out struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.LeaseID == "" {
		t.Fatalf("no lease_id in %s", raw)
	}
	return out.LeaseID
}

func resourcesFrom(t *testing.T, raw []byte) []string {
	t.Helper()
	var out struct {
		Resources []string `json:"resources"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Resources
}

func TestAcquireDeviceSelector(t *testing.T) {
	h := startGateway(t)
	ghost := h.createAgent(t, "ghost:desktop")
	raw := h.do(t, ghost, "POST", "/v1/leases", map[string]any{"device": "ghost", "resources": []string{"desktop"}}, http.StatusNotFound)
	if code := errCode(t, raw); code != proto.NO_MATCH {
		t.Fatalf("unknown device want NO_MATCH got %s (%s)", code, raw)
	}
	offline := h.createAgent(t, "mac1:desktop", "mac1:browser:work")
	h.addDevice(t, "mac1")
	raw = h.do(t, offline, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"desktop"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("offline device want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	setOnline(t, h, "mac1")
	raw = acquireBody(t, h, offline, map[string]any{"device": "mac1", "resources": []string{"desktop", "browser:work"}}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 2 || got[0] != "desktop" || got[1] != "browser:work" {
		t.Fatalf("resources=%v", got)
	}
	// 单资源旧字段仍然是一个资源的合法形态（mac1 的桌面仍被上一个租约持有，
	// 桌面与一切互斥，所以换 mac2 验证表单）。
	h.addDevice(t, "mac2")
	setOnline(t, h, "mac2")
	legacy := h.createAgent(t, "mac2:echo")
	raw = acquireBody(t, h, legacy, map[string]any{"device": "mac2", "resource": "echo"}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 1 || got[0] != "echo" {
		t.Fatalf("legacy resource form=%v", got)
	}
}

func TestLeaseMutexMatrixHTTP(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	a := h.createAgent(t, "mac1:desktop", "mac1:browser:work", "mac1:browser:personal", "mac1:echo")
	b := h.createAgent(t, "mac1:desktop", "mac1:browser:work", "mac1:browser:personal", "mac1:echo")

	// 一个租约同时拿桌面与浏览器是合法形态。
	l1 := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{"desktop", "browser:work"}}, http.StatusOK))
	raw := h.do(t, b, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"desktop"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("second desktop want BUSY got %s (%s)", code, raw)
	}
	raw = h.do(t, b, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"browser:work"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("browser vs desktop want BUSY got %s (%s)", code, raw)
	}
	raw = h.do(t, b, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"browser:personal"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("any browser vs desktop want BUSY got %s (%s)", code, raw)
	}

	// 部分归还桌面后浏览器仍被持有；桌面走回收序列，清理完成前互斥延续。
	raw = h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l1, "resource": "desktop"}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 1 || got[0] != "browser:work" {
		t.Fatalf("after partial desktop release resources=%v (%s)", got, raw)
	}
	l3 := leaseIDFrom(t, acquireBody(t, h, b, map[string]any{"device": "mac1", "resources": []string{"browser:personal"}, "wait_seconds": 30}, http.StatusOK))
	// 同一令牌的两份租约互为其他持有者：b 持 browser:personal 时拿不到桌面。
	raw = h.do(t, b, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"desktop"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("own second lease desktop want BUSY got %s (%s)", code, raw)
	}
	h.do(t, b, "POST", "/v1/leases/release", map[string]string{"lease_id": l3}, http.StatusOK)
	// a 全量归还后 b 才能拿桌面（l1 还持有 browser:work）；归还触发 draining，--wait 排队。
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l1}, http.StatusOK)
	l4 := leaseIDFrom(t, acquireBody(t, h, b, map[string]any{"device": "mac1", "resources": []string{"desktop"}, "wait_seconds": 30}, http.StatusOK))

	// 全拿或全不拿：b 自己的 l4 持有 desktop，申请 [echo, desktop] 全部失败且不留行。
	raw = h.do(t, b, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"echo", "desktop"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("all-or-nothing want BUSY got %s (%s)", code, raw)
	}
	var rows int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM lease_resources WHERE lease_id NOT IN (SELECT id FROM leases)`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("failed all-or-nothing request left %d dangling resource rows", rows)
	}
	_ = l4
}

func TestQuarantinedMutexContinuation(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	a := h.createAgent(t, "mac1:desktop", "mac1:browser:work", "mac1:browser:personal")
	// 桌面隔离（反例 26）：浏览器申请立即 DEVICE_UNAVAILABLE，不排队。
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', 'desktop', 'quarantined', 0)`); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, a, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"browser:work"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("desktop quarantined -> browser want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	// 桌面本身也不可授。
	raw = h.do(t, a, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"desktop"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("quarantined resource want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	// 桌面隔离时不授任何浏览器（设计：桌面不干净，旧进程可能还在操作整个会话）。
	raw = h.do(t, a, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"browser:personal"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("desktop quarantined -> sibling browser also blocked want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}

	// 浏览器隔离时桌面申请被拒，兄弟 profile 不受影响（在另一台设备上验证，
	// mac1 的桌面仍处于第一段的隔离状态）。
	h.addDevice(t, "mac2")
	setOnline(t, h, "mac2")
	c := h.createAgent(t, "mac2:desktop", "mac2:browser:work", "mac2:browser:personal")
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac2', 'browser:work', 'draining', 0)`); err != nil {
		t.Fatal(err)
	}
	raw = h.do(t, c, "POST", "/v1/leases", map[string]any{"device": "mac2", "resources": []string{"desktop"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("browser draining -> desktop want BUSY (queueable) got %s (%s)", code, raw)
	}
	acquireBody(t, h, c, map[string]any{"device": "mac2", "resources": []string{"browser:personal"}}, http.StatusOK)
}

func TestLeaseQueueAndFairness(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	a := h.createAgent(t, "mac1:desktop", "mac1:browser:work")
	b := h.createAgent(t, "mac1:desktop", "mac1:browser:work")
	c := h.createAgent(t, "mac1:desktop", "mac1:browser:work")

	lA := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{"desktop"}}, http.StatusOK))

	// B 带 --wait 排队等桌面。
	bDone := make(chan []byte, 1)
	go func() {
		raw, err := func() ([]byte, error) {
			reqBody, _ := json.Marshal(map[string]any{"device": "mac1", "resources": []string{"desktop"}, "wait_seconds": 20})
			req, _ := http.NewRequest("POST", h.url+"/v1/leases", bytes.NewReader(reqBody))
			req.Header.Set("Authorization", "Bearer "+b)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			buf := &bytes.Buffer{}
			_, _ = buf.ReadFrom(resp.Body)
			return buf.Bytes(), nil
		}()
		if err != nil {
			bDone <- []byte(err.Error())
			return
		}
		bDone <- raw
	}()
	waitFor(t, "b enters queue", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})

	// 互斥：桌面在队（被 A 持有）时，浏览器申请被矩阵直接拒绝。
	raw := h.do(t, c, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"browser:work"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("browser must not jump queued desktop want BUSY got %s (%s)", code, raw)
	}

	// C 也排队；A 归还后按到达顺序先给 B（桌面），C 继续等。
	cDone := make(chan []byte, 1)
	go func() {
		reqBody, _ := json.Marshal(map[string]any{"device": "mac1", "resources": []string{"browser:work"}, "wait_seconds": 20})
		req, _ := http.NewRequest("POST", h.url+"/v1/leases", bytes.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+c)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cDone <- []byte(err.Error())
			return
		}
		defer resp.Body.Close()
		buf := &bytes.Buffer{}
		_, _ = buf.ReadFrom(resp.Body)
		cDone <- buf.Bytes()
	}()
	waitFor(t, "c enters queue", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 2
	})
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": lA}, http.StatusOK)
	bRaw := <-bDone
	if !bytes.Contains(bRaw, []byte(`"desktop"`)) {
		t.Fatalf("b want desktop lease, got %s", bRaw)
	}
	waitFor(t, "c still queued", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})
	// B 归还桌面后 C 的浏览器申请才被授予。
	lB := leaseIDFrom(t, bRaw)
	h.do(t, b, "POST", "/v1/leases/release", map[string]string{"lease_id": lB}, http.StatusOK)
	cRaw := <-cDone
	if !bytes.Contains(cRaw, []byte(`"browser:work"`)) {
		t.Fatalf("c want browser lease, got %s", cRaw)
	}
	// 队列已清空。
	waitFor(t, "queue drained", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 0
	})
}

func TestAntiDeadlockNoQueueForHolder(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	a := h.createAgent(t, "mac1:echo", "mac1:browser:work", "mac1:browser:personal", "mac1:desktop")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	// 占住 browser:work 的对手，让 a 对该资源的申请必须等待。
	holder := h.createAgent(t, "mac1:browser:work")
	acquireBody(t, h, holder, map[string]any{"device": "mac1", "resources": []string{"browser:work"}}, http.StatusOK)

	// 反例 9：已持有租约的令牌排队申请新资源被拒绝（立即 BUSY，不入队）。
	// 桌面申请同时被对手的 browser:work（互斥）与自己的 echo 租约（桌面与一切互斥）拦下。
	start := time.Now()
	raw := h.do(t, a, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"desktop"}, "wait_seconds": 30}, http.StatusConflict)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("holder request waited %v instead of failing immediately", elapsed)
	}
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("want BUSY got %s (%s)", code, raw)
	}
	h.g.mu.Lock()
	queued := len(h.g.queue)
	h.g.mu.Unlock()
	if queued != 0 {
		t.Fatalf("holder request entered queue: %d", queued)
	}

	// 同一令牌追加资源也立即成功或失败（不排队）。
	raw = h.do(t, a, "POST", "/v1/leases/extend", map[string]any{"lease_id": l, "add_resources": []string{"browser:work"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("extend busy want BUSY got %s (%s)", code, raw)
	}
	raw = h.do(t, a, "POST", "/v1/leases/extend", map[string]any{"lease_id": l, "add_resources": []string{"echo"}}, http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("extend duplicate want BAD_REQUEST got %s (%s)", code, raw)
	}
	// 空闲且不冲突的资源追加立即成功。
	raw = h.do(t, a, "POST", "/v1/leases/extend", map[string]any{"lease_id": l, "add_resources": []string{"browser:personal"}}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 2 {
		t.Fatalf("extend resources=%v (%s)", got, raw)
	}
}

func TestRenewExpiryAndCallRenewal(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))

	// 续期延长到期时间，但不改写租约自身 TTL。
	raw := h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": l, "ttl_seconds": 3600}, http.StatusOK)
	var out struct {
		ExpiresAt int64 `json:"expires_at"`
		TTL       int64 `json:"ttl_seconds"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	wantTTL := int64(lease.DefaultTTL / time.Second)
	if out.TTL != wantTTL {
		t.Fatalf("renew rewrote ttl=%d want %d", out.TTL, wantTTL)
	}
	now := h.g.clock.Now().Unix()
	if out.ExpiresAt < now+3599 || out.ExpiresAt > now+3601 {
		t.Fatalf("renew expires_at=%d now=%d", out.ExpiresAt, now)
	}
	var dbExpires int64
	if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, l).Scan(&dbExpires); err != nil {
		t.Fatal(err)
	}
	if dbExpires != out.ExpiresAt {
		t.Fatalf("db expires=%d response=%d", dbExpires, out.ExpiresAt)
	}

	// 到期后续期与调用都返回 LEASE_EXPIRED，且租约被标记待回收。
	if _, err := h.g.db.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`, h.g.clock.Now().Unix()-10, l); err != nil {
		t.Fatal(err)
	}
	raw = h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": l}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.LEASE_EXPIRED {
		t.Fatalf("expired renew want LEASE_EXPIRED got %s (%s)", code, raw)
	}
	var pending int64
	var reason string
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at, reclaim_reason FROM leases WHERE id = ?`, l).Scan(&pending, &reason); err != nil {
		t.Fatal(err)
	}
	if pending == 0 || reason != lease.ReclaimExpired {
		t.Fatalf("expired lease not marked pending: pending=%d reason=%q", pending, reason)
	}
	raw = h.do(t, a, "POST", "/v1/calls", map[string]any{
		"call_id": "c_expired", "lease_id": l, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{}`),
	}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.LEASE_EXPIRED {
		t.Fatalf("expired call want LEASE_EXPIRED got %s (%s)", code, raw)
	}
}

func TestCallRenewsLease(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 120}, http.StatusOK))
	var before int64
	if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, l).Scan(&before); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	h.do(t, a, "POST", "/v1/calls", map[string]any{
		"call_id": "c_renew", "lease_id": l, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{"m":"x"}`),
	}, http.StatusOK)
	var after int64
	if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, l).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatalf("call did not renew lease: before=%d after=%d", before, after)
	}
}

// PR#6 收口：调用即续期只在确认节点在线、调用真正下发时落库；
// 节点离线返回 DEVICE_UNAVAILABLE 的调用不续期（到期时间不变）。
func TestOfflineCallDoesNotRenewLease(t *testing.T) {
	h := startGateway(t)
	stopNode := startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 120}, http.StatusOK))
	expires := func() int64 {
		t.Helper()
		var v int64
		if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, l).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := expires()
	// 跨秒等待：expires_at 是秒级 Unix 时间，同秒内前后相等会让断言失效。
	time.Sleep(1100 * time.Millisecond)
	stopNode()
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	raw := h.do(t, a, "POST", "/v1/calls", map[string]any{
		"call_id": "c_offline", "lease_id": l, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{}`),
	}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("offline call want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	if after := expires(); after != before {
		t.Fatalf("offline call renewed lease: before=%d after=%d", before, after)
	}
}

func TestOfflineRenewDeniedAndReleasePending(t *testing.T) {
	h := startGateway(t)
	stopNode := startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))

	// 反例 6（网关部分）：断连期间续期被拒绝 DEVICE_UNAVAILABLE。
	// 停掉节点进程，避免它的自动重连把设备拉回 online。
	stopNode()
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	raw := h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": l}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("offline renew want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	// 离线归还：立即成功并标记待回收，互斥延续。
	raw = h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	if !bytes.Contains(raw, []byte(`"reclaim_pending":true`)) || !bytes.Contains(raw, []byte(lease.ReclaimOffline)) {
		t.Fatalf("offline release want pending reclaim, got %s", raw)
	}
	b := h.createAgent(t, "mac1:echo")
	// 设备重新在线后（节点未连回也无妨，租约互斥看网关侧占用）验证互斥延续。
	setOnline(t, h, "mac1")
	raw = h.do(t, b, "POST", "/v1/leases", map[string]any{"device": "mac1", "resource": "echo"}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("pending-reclaim resource must stay occupied want BUSY got %s (%s)", code, raw)
	}
}

func TestPartialRelease(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	a := h.createAgent(t, "mac1:echo", "mac1:browser:work")
	b := h.createAgent(t, "mac1:echo", "mac1:browser:work")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{"echo", "browser:work"}}, http.StatusOK))

	// 部分归还 echo 后 browser:work 仍被持有；echo 走回收序列，--wait 等完成。
	raw := h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l, "resource": "echo"}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 1 || got[0] != "browser:work" {
		t.Fatalf("after partial release resources=%v (%s)", got, raw)
	}
	acquireBody(t, h, b, map[string]any{"device": "mac1", "resources": []string{"echo"}, "wait_seconds": 30}, http.StatusOK)
	raw = h.do(t, b, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"browser:work"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("held browser:work must stay occupied want BUSY got %s (%s)", code, raw)
	}
	// 对不属于租约的资源部分归还不成立。
	raw = h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l, "resource": "desktop"}, http.StatusNotFound)
	if code := errCode(t, raw); code != proto.NOT_FOUND {
		t.Fatalf("partial release of foreign resource want NOT_FOUND got %s (%s)", code, raw)
	}
	// 全量归还释放全部资源行。
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	var unstamped int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM lease_resources WHERE lease_id = ? AND released_at IS NULL`, l).Scan(&unstamped); err != nil {
		t.Fatal(err)
	}
	if unstamped != 0 {
		t.Fatalf("full release left %d unstamped resource rows", unstamped)
	}
	// 回收完成后 browser:work 可被他人获得；b 仍持有 echo（防死锁不排队），
	// 用无持有的 c 带 --wait 排队等 draining 解除。
	c := h.createAgent(t, "mac1:browser:work")
	acquireBody(t, h, c, map[string]any{"device": "mac1", "resources": []string{"browser:work"}, "wait_seconds": 30}, http.StatusOK)
}

func TestGatewayRestartExtension(t *testing.T) {
	dir := t.TempDir()
	clock := &manualClock{t: time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)}
	g1, err := Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	plain, rec, err := newToken(proto.KindAgent, "u1", "")
	if err != nil {
		t.Fatal(err)
	}
	rec.resources = []resourceGrant{{device: "mac1", resource: "desktop"}}
	if err := g1.insertToken(rec); err != nil {
		t.Fatal(err)
	}
	_, nodeRec, err := newToken(proto.KindNode, "", "mac1")
	if err != nil {
		t.Fatal(err)
	}
	if err := g1.insertDevice("mac1", nodeRec.id); err != nil {
		t.Fatal(err)
	}
	now := clock.Now().UTC()
	// 正常租约：剩余 1 小时；早已过期的租约：启动时应标记待回收。
	l1 := lease.Acquire(now, "l_alive", "mac1", rec.id, []string{"desktop"}, time.Hour)
	l2 := lease.Acquire(now.Add(-2*time.Hour), "l_dead", "mac1", rec.id, []string{"echo"}, time.Minute)
	if err := g1.insertLease(l1); err != nil {
		t.Fatal(err)
	}
	if err := g1.insertLease(l2); err != nil {
		t.Fatal(err)
	}
	_ = plain
	// 心跳已在启动时写过存活时间戳；关闭模拟停机。
	if err := g1.Close(); err != nil {
		t.Fatal(err)
	}

	downtime := clock.Now().UTC().Add(10 * time.Minute)
	clock.Set(downtime)
	g2, err := Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer g2.Close()
	out, err := g2.getLease("l_alive")
	if err != nil {
		t.Fatal(err)
	}
	// 顺延后剩余时长接近 1 小时（不少于 60 秒；不超过硬上限）；
	// 心跳周期可能让 last_alive 略晚于 T0，因此给 5 秒误差窗。
	remaining := out.ExpiresAt.Sub(downtime)
	if remaining > time.Hour+5*time.Second || remaining < time.Hour-6*time.Second {
		t.Fatalf("extended remaining=%v, want ~1h", remaining)
	}
	if out.ReclaimPendingAt != nil {
		t.Fatal("restart must not quarantine a live lease")
	}
	dead, err := g2.getLease("l_dead")
	if err != nil {
		t.Fatal(err)
	}
	if dead.ReclaimPendingAt == nil {
		t.Fatal("lease expired during downtime must be marked pending reclaim")
	}
	// 待回收租约不参与恢复：再重启一次到期时间不变。
	deadExpiry := dead.ExpiresAt
	if err := g2.Close(); err != nil {
		t.Fatal(err)
	}
	clock.Set(downtime.Add(time.Minute))
	g3, err := Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer g3.Close()
	dead2, err := g3.getLease("l_dead")
	if err != nil {
		t.Fatal(err)
	}
	if !dead2.ExpiresAt.Equal(deadExpiry) {
		t.Fatalf("pending-reclaim lease participated in recovery: %v -> %v", deadExpiry, dead2.ExpiresAt)
	}
	alive2, err := g3.getLease("l_alive")
	if err != nil {
		t.Fatal(err)
	}
	// 第二次顺延：剩余再次约 1 小时。
	r2 := alive2.ExpiresAt.Sub(clock.Now().UTC())
	if r2 > time.Hour+5*time.Second || r2 < time.Hour-6*time.Second {
		t.Fatalf("second recovery remaining=%v, want ~1h", r2)
	}
}

func TestSweeperMarksExpired(t *testing.T) {
	old := heartbeatInterval
	heartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { heartbeatInterval = old })
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 1}, http.StatusOK))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pending sql.NullInt64
		if err := h.g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = ?`, l).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending.Valid {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("sweeper never marked the expired lease")
}

// TestFairnessQueueNoJump 是防饿死的可达场景：X 持有 browser:work，
// Y 用 --wait 排队等桌面（被 browser:work 互斥拦下）；此时 Z 申请
// 空闲且与 browser:work 不冲突的 browser:personal——没有防饿死时 Z
// 会立即拿到，设计要求 Z 不插队：无 --wait 立即 BUSY，带 --wait 排到 Y
// 之后。X 归还后 Y 拿到桌面，Y 归还后才轮到 Z。
func TestFairnessQueueNoJump(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	x := h.createAgent(t, "mac1:browser:work")
	y := h.createAgent(t, "mac1:desktop")
	z := h.createAgent(t, "mac1:browser:personal")

	acquireBody(t, h, x, map[string]any{"device": "mac1", "resources": []string{"browser:work"}}, http.StatusOK)
	var xID string
	if err := h.g.db.QueryRow(`SELECT id FROM leases WHERE holder_token_id = ?`, func() string { id, _ := h.g.lookupToken(x); return id.tokenID }()).Scan(&xID); err != nil {
		t.Fatal(err)
	}

	// Y --wait 排队等桌面。
	yDone := make(chan []byte, 1)
	go func() {
		yDone <- postAcquire(t, h.url, y, map[string]any{"device": "mac1", "resources": []string{"desktop"}, "wait_seconds": 20})
	}()
	waitFor(t, "y queues for desktop", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})

	// Z 无 --wait 申请空闲的 browser:personal：防饿死拦下，立即 BUSY。
	raw := h.do(t, z, "POST", "/v1/leases", map[string]any{"device": "mac1", "resources": []string{"browser:personal"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("z must not jump queued desktop want BUSY got %s (%s)", code, raw)
	}

	// Z 带 --wait 排到 Y 之后。
	zDone := make(chan []byte, 1)
	go func() {
		zDone <- postAcquire(t, h.url, z, map[string]any{"device": "mac1", "resources": []string{"browser:personal"}, "wait_seconds": 20})
	}()
	waitFor(t, "z queues behind y", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 2
	})

	// X 归还后 Y 拿到桌面；Z 被桌面互斥继续拦住。
	h.do(t, x, "POST", "/v1/leases/release", map[string]string{"lease_id": xID}, http.StatusOK)
	yRaw := <-yDone
	if !bytes.Contains(yRaw, []byte(`"desktop"`)) {
		t.Fatalf("y want desktop after x releases, got %s", yRaw)
	}
	waitFor(t, "z still queued behind desktop holder", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})
	// Y 归还桌面后才轮到 Z。
	var yID struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal(yRaw, &yID); err != nil {
		t.Fatal(err)
	}
	h.do(t, y, "POST", "/v1/leases/release", map[string]string{"lease_id": yID.LeaseID}, http.StatusOK)
	zRaw := <-zDone
	if !bytes.Contains(zRaw, []byte(`"browser:personal"`)) {
		t.Fatalf("z want browser:personal after y releases, got %s", zRaw)
	}
}

func TestNoMatchAndBusyForSelector(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	a := h.createAgent(t, "mac1:echo")
	leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	// 全忙：同资源第二个申请者。
	b := h.createAgent(t, "mac1:echo")
	raw := h.do(t, b, "POST", "/v1/leases", map[string]any{"device": "mac1", "resource": "echo"}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("all busy want BUSY got %s (%s)", code, raw)
	}
}

// draining 期间 --wait 申请入队，回收完成后拿到租约（错误表：暂时被占 → BUSY；
// 反例 26 的 DEVICE_UNAVAILABLE 只针对 quarantined）。
func TestDrainingWaitQueuedUntilReclaimDone(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	a := h.createAgent(t, "mac1:echo")
	b := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 120}, http.StatusOK))
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	done := make(chan []byte, 1)
	go func() {
		done <- postAcquire(t, h.url, b, map[string]any{"device": "mac1", "resource": "echo", "wait_seconds": 10})
	}()
	select {
	case raw := <-done:
		if id := leaseIDFrom(t, raw); id == "" || id == l {
			t.Fatalf("queued acquire want fresh lease, got %s", raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("--wait acquire never granted after reclaim")
	}
}
