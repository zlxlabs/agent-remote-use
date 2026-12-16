package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// queuedBody 给手工构造的排队申请注入前置句柄字段（#494 客户端行为），
// 供绕过 postAcquire 的测试复用。
func queuedBody(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	id, secret, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	body["lease_id"] = id
	body["holder_key_hash"] = proto.HashLeaseSecret(secret)
	return body
}

// mustLeaseID 生成测试用前置租约号（#494：queueEntry 授予用 entry.leaseID
// 落库，直接构造条目的测试须补唯一号）。
func mustLeaseID(t *testing.T) string {
	t.Helper()
	id, _, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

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

// acquireBody 模拟真实客户端发 POST /v1/leases（#494 客户端前置生成句柄）：
// 注入 lease_id 与 holder_key_hash；测试显式传入（校验/冲突用例）时不覆盖。
// 成功响应由本辅助补 lease 字段，与真实客户端行为一致（网关响应不含句柄），
// 供 leaseIDFrom 等既有断言继续使用。
func acquireBody(t *testing.T, h *harness, token string, body map[string]any, wantStatus int) []byte {
	t.Helper()
	// holder 是申请的必填字段（#215）；测试统一用固定标签，缺省时补齐，
	// 显式传 holder 的测试（校验用）不受影响。
	if _, ok := body["holder"]; !ok {
		body["holder"] = "t"
	}
	handle := ""
	if _, ok := body["lease_id"]; !ok {
		id, secret, err := proto.NewLeaseHandle()
		if err != nil {
			t.Fatal(err)
		}
		body["lease_id"] = id
		body["holder_key_hash"] = proto.HashLeaseSecret(secret)
		handle = id + "." + secret
	}
	raw := h.do(t, token, "POST", "/v1/leases", body, wantStatus)
	if handle != "" && wantStatus == http.StatusOK {
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("acquire response not JSON: %s", raw)
		}
		out["lease"] = handle
		b, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		raw = b
	}
	return raw
}

// postAcquire 发起带 --wait 语义的长连接申请（#494：注入前置句柄字段，
// 成功响应补 lease 字段），返回响应体；供后台 goroutine 使用。
func postAcquire(t *testing.T, url, token string, body map[string]any) []byte {
	t.Helper()
	if _, ok := body["holder"]; !ok {
		body["holder"] = "t"
	}
	handle := ""
	if _, ok := body["lease_id"]; !ok {
		id, secret, err := proto.NewLeaseHandle()
		if err != nil {
			return []byte(err.Error())
		}
		body["lease_id"] = id
		body["holder_key_hash"] = proto.HashLeaseSecret(secret)
		handle = id + "." + secret
	}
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
	raw := buf.Bytes()
	if handle != "" && resp.StatusCode == http.StatusOK {
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			return raw
		}
		out["lease"] = handle
		b, err := json.Marshal(out)
		if err != nil {
			return raw
		}
		raw = b
	}
	return raw
}

// leaseIDFrom 取 acquire 响应里的 lease 句柄（#215 起 holder 操作都用句柄）。
func leaseIDFrom(t *testing.T, raw []byte) string {
	t.Helper()
	var out struct {
		Lease string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Lease == "" {
		t.Fatalf("no lease handle in %s", raw)
	}
	return out.Lease
}

// leaseRawID 从句柄拆出裸租约号（查库、断言 lease_id 字段用）。
func leaseRawID(handle string) string {
	id, _, _ := strings.Cut(handle, ".")
	return id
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
	ghost := h.createAgent(t, "ghost:desktop:agent-desktop")
	raw := acquireBody(t, h, ghost, map[string]any{"holder": "t", "device": "ghost", "resources": []string{"desktop:agent-desktop"}}, http.StatusNotFound)
	if code := errCode(t, raw); code != proto.NO_MATCH {
		t.Fatalf("unknown device want NO_MATCH got %s (%s)", code, raw)
	}
	offline := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work")
	h.addDevice(t, "mac1")
	raw = acquireBody(t, h, offline, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("offline device want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "desktop:agent-desktop", "browser:webbridge:work")
	raw = acquireBody(t, h, offline, map[string]any{"device": "mac1", "resources": []string{"desktop:agent-desktop", "browser:webbridge:work"}}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 2 || got[0] != "desktop:agent-desktop" || got[1] != "browser:webbridge:work" {
		t.Fatalf("resources=%v", got)
	}
	// 单资源旧字段仍然是一个资源的合法形态（mac1 的桌面仍被上一个租约持有，
	// 桌面与一切互斥，所以换 mac2 验证表单）。
	h.addDevice(t, "mac2")
	setOnline(t, h, "mac2")
	h.declareResources(t, "mac2", "echo")
	legacy := h.createAgent(t, "mac2:echo")
	raw = acquireBody(t, h, legacy, map[string]any{"device": "mac2", "resource": "echo"}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 1 || got[0] != "echo" {
		t.Fatalf("legacy resource form=%v", got)
	}
}

func TestLeaseMutexMatrixHTTP(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{
		"desktop:agent-desktop": "desktop", "browser:webbridge:work": "webbridge", "browser:webbridge:personal": "webbridge", "echo": "echo",
	})
	a := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work", "mac1:browser:webbridge:personal", "mac1:echo")
	b := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work", "mac1:browser:webbridge:personal", "mac1:echo")

	// 一个租约同时拿桌面与浏览器是合法形态。
	l1 := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{"desktop:agent-desktop", "browser:webbridge:work"}}, http.StatusOK))
	raw := acquireBody(t, h, b, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("second desktop want BUSY got %s (%s)", code, raw)
	}
	raw = acquireBody(t, h, b, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"browser:webbridge:work"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("browser vs desktop want BUSY got %s (%s)", code, raw)
	}
	raw = acquireBody(t, h, b, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"browser:webbridge:personal"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("any browser vs desktop want BUSY got %s (%s)", code, raw)
	}

	// 部分归还桌面后浏览器仍被持有；桌面走回收序列，清理完成前互斥延续。
	raw = h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l1, "resource": "desktop:agent-desktop"}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 1 || got[0] != "browser:webbridge:work" {
		t.Fatalf("after partial desktop release resources=%v (%s)", got, raw)
	}
	l3 := leaseIDFrom(t, acquireBody(t, h, b, map[string]any{"device": "mac1", "resources": []string{"browser:webbridge:personal"}, "wait_seconds": 30}, http.StatusOK))
	// 同一令牌的两份租约互为其他持有者：b 持 browser:webbridge:personal 时拿不到桌面。
	raw = acquireBody(t, h, b, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("own second lease desktop want BUSY got %s (%s)", code, raw)
	}
	h.do(t, b, "POST", "/v1/leases/release", map[string]string{"lease_id": l3}, http.StatusOK)
	// a 全量归还后 b 才能拿桌面（l1 还持有 browser:webbridge:work）；归还触发 draining，--wait 排队。
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l1}, http.StatusOK)
	l4 := leaseIDFrom(t, acquireBody(t, h, b, map[string]any{"device": "mac1", "resources": []string{"desktop:agent-desktop"}, "wait_seconds": 30}, http.StatusOK))

	// 全拿或全不拿：b 自己的 l4 持有 desktop，申请 [echo, desktop] 全部失败且不留行。
	raw = acquireBody(t, h, b, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"echo", "desktop:agent-desktop"}}, http.StatusConflict)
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

func TestLeaseQueueAndFairness(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{
		"desktop:agent-desktop": "desktop", "browser:webbridge:work": "webbridge",
	})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	a := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work")
	b := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work")
	c := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work")

	lA := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{"desktop:agent-desktop"}}, http.StatusOK))

	// B 带 --wait 排队等桌面。
	bDone := make(chan []byte, 1)
	go func() {
		bDone <- postAcquire(t, h.url, b, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop"}, "wait_seconds": 20})
	}()
	waitFor(t, "b enters queue", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})

	// 互斥：桌面在队（被 A 持有）时，浏览器申请被矩阵直接拒绝。
	raw := acquireBody(t, h, c, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"browser:webbridge:work"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("browser must not jump queued desktop want BUSY got %s (%s)", code, raw)
	}

	// C 也排队；A 归还后按到达顺序先给 B（桌面），C 继续等。
	cDone := make(chan []byte, 1)
	go func() {
		cDone <- postAcquire(t, h.url, c, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"browser:webbridge:work"}, "wait_seconds": 20})
	}()
	waitFor(t, "c enters queue", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 2
	})
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": lA}, http.StatusOK)
	bRaw := <-bDone
	if !bytes.Contains(bRaw, []byte(`"desktop:agent-desktop"`)) {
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
	if !bytes.Contains(cRaw, []byte(`"browser:webbridge:work"`)) {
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
	h.declareResources(t, "mac1", "echo", "browser:webbridge:work", "browser:webbridge:personal", "desktop:agent-desktop")
	a := h.createAgent(t, "mac1:echo", "mac1:browser:webbridge:work", "mac1:browser:webbridge:personal", "mac1:desktop:agent-desktop")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	// 占住 browser:webbridge:work 的对手，让 a 对该资源的申请必须等待。
	holder := h.createAgent(t, "mac1:browser:webbridge:work")
	acquireBody(t, h, holder, map[string]any{"device": "mac1", "resources": []string{"browser:webbridge:work"}}, http.StatusOK)

	// 反例 9：已持有租约的令牌排队申请新资源被拒绝（立即 BUSY，不入队）。
	// 桌面申请同时被对手的 browser:webbridge:work（互斥）与自己的 echo 租约（桌面与一切互斥）拦下。
	start := time.Now()
	raw := acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop"}, "wait_seconds": 30}, http.StatusConflict)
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
	raw = h.do(t, a, "POST", "/v1/leases/extend", map[string]any{"lease_id": l, "add_resources": []string{"browser:webbridge:work"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("extend busy want BUSY got %s (%s)", code, raw)
	}
	raw = h.do(t, a, "POST", "/v1/leases/extend", map[string]any{"lease_id": l, "add_resources": []string{"echo"}}, http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("extend duplicate want BAD_REQUEST got %s (%s)", code, raw)
	}
	// 空闲且不冲突的资源追加立即成功。
	raw = h.do(t, a, "POST", "/v1/leases/extend", map[string]any{"lease_id": l, "add_resources": []string{"browser:webbridge:personal"}}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 2 {
		t.Fatalf("extend resources=%v (%s)", got, raw)
	}
}

func TestRenewExpiryAndCallRenewal(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	h.bindResourceAdapter(t, "mac1", "echo", "echo")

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
	if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, leaseRawID(l)).Scan(&dbExpires); err != nil {
		t.Fatal(err)
	}
	if dbExpires != out.ExpiresAt {
		t.Fatalf("db expires=%d response=%d", dbExpires, out.ExpiresAt)
	}

	// 到期后续期与调用都返回 LEASE_EXPIRED；renew 只拒绝不落半套状态，
	// 转态与派发统一归清扫（#449 A3）。
	if _, err := h.g.db.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`, h.g.clock.Now().Unix()-10, leaseRawID(l)); err != nil {
		t.Fatal(err)
	}
	raw = h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": l}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.LEASE_EXPIRED {
		t.Fatalf("expired renew want LEASE_EXPIRED got %s (%s)", code, raw)
	}
	var unmarked int
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at IS NULL FROM leases WHERE id = ?`, leaseRawID(l)).Scan(&unmarked); err != nil {
		t.Fatal(err)
	}
	if unmarked != 1 {
		t.Fatal("expired renew must not write reclaim_pending_at; sweeping owns the transition")
	}
	h.g.sweepExpiredNow()
	var pending int64
	var reason string
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at, reclaim_reason FROM leases WHERE id = ?`, leaseRawID(l)).Scan(&pending, &reason); err != nil {
		t.Fatal(err)
	}
	if pending == 0 || reason != lease.ReclaimExpired {
		t.Fatalf("sweep did not mark expired lease pending: pending=%d reason=%q", pending, reason)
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
	if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, leaseRawID(l)).Scan(&before); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	h.do(t, a, "POST", "/v1/calls", map[string]any{
		"call_id": "c_renew", "lease_id": l, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{"m":"x"}`),
	}, http.StatusOK)
	var after int64
	if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, leaseRawID(l)).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatalf("call did not renew lease: before=%d after=%d", before, after)
	}
}

func TestPartialRelease(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{
		"echo": "echo", "browser:webbridge:work": "webbridge",
	})
	a := h.createAgent(t, "mac1:echo", "mac1:browser:webbridge:work")
	b := h.createAgent(t, "mac1:echo", "mac1:browser:webbridge:work")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{"echo", "browser:webbridge:work"}}, http.StatusOK))

	// 部分归还 echo 后 browser:webbridge:work 仍被持有；echo 走回收序列，--wait 等完成。
	raw := h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l, "resource": "echo"}, http.StatusOK)
	if got := resourcesFrom(t, raw); len(got) != 1 || got[0] != "browser:webbridge:work" {
		t.Fatalf("after partial release resources=%v (%s)", got, raw)
	}
	acquireBody(t, h, b, map[string]any{"device": "mac1", "resources": []string{"echo"}, "wait_seconds": 30}, http.StatusOK)
	raw = acquireBody(t, h, b, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"browser:webbridge:work"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("held browser:webbridge:work must stay occupied want BUSY got %s (%s)", code, raw)
	}
	// 对不属于租约的资源部分归还不成立。
	raw = h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l, "resource": "desktop:agent-desktop"}, http.StatusNotFound)
	if code := errCode(t, raw); code != proto.NOT_FOUND {
		t.Fatalf("partial release of foreign resource want NOT_FOUND got %s (%s)", code, raw)
	}
	// 全量归还记放手；回收完成后才释放全部资源行。
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	// 回收完成后 browser:webbridge:work 可被他人获得；b 仍持有 echo（防死锁不排队），
	// 用无持有的 c 带 --wait 排队等 draining 解除。
	c := h.createAgent(t, "mac1:browser:webbridge:work")
	acquireBody(t, h, c, map[string]any{"device": "mac1", "resources": []string{"browser:webbridge:work"}, "wait_seconds": 30}, http.StatusOK)
	var unstamped int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM lease_resources WHERE lease_id = ? AND released_at IS NULL`, leaseRawID(l)).Scan(&unstamped); err != nil {
		t.Fatal(err)
	}
	if unstamped != 0 {
		t.Fatalf("completed reclaim left %d unstamped resource rows", unstamped)
	}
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
	rec.resources = []resourceGrant{{device: "mac1", resource: "desktop:agent-desktop"}, {device: "mac1", resource: "echo"}}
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
	l1 := lease.Acquire(now, "l_alive", "mac1", rec.id, []string{"desktop:agent-desktop"}, time.Hour)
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

// TestFairnessQueueNoJump 是防饿死的可达场景：X 持有 browser:webbridge:work，
// Y 用 --wait 排队等桌面（被 browser:webbridge:work 互斥拦下）；此时 Z 申请
// 空闲且与 browser:webbridge:work 不冲突的 browser:webbridge:personal——没有防饿死时 Z
// 会立即拿到，设计要求 Z 不插队：无 --wait 立即 BUSY，带 --wait 排到 Y
// 之后。X 归还后 Y 拿到桌面，Y 归还后才轮到 Z。
func TestFairnessQueueNoJump(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{
		"browser:webbridge:work": "webbridge", "desktop:agent-desktop": "desktop", "browser:webbridge:personal": "webbridge",
	})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	x := h.createAgent(t, "mac1:browser:webbridge:work")
	y := h.createAgent(t, "mac1:desktop:agent-desktop")
	z := h.createAgent(t, "mac1:browser:webbridge:personal")

	xID := leaseIDFrom(t, acquireBody(t, h, x, map[string]any{"device": "mac1", "resources": []string{"browser:webbridge:work"}}, http.StatusOK))

	// Y --wait 排队等桌面。
	yDone := make(chan []byte, 1)
	go func() {
		yDone <- postAcquire(t, h.url, y, map[string]any{"device": "mac1", "resources": []string{"desktop:agent-desktop"}, "wait_seconds": 20})
	}()
	waitFor(t, "y queues for desktop", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})

	// Z 无 --wait 申请空闲的 browser:webbridge:personal：防饿死拦下，立即 BUSY。
	raw := acquireBody(t, h, z, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"browser:webbridge:personal"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("z must not jump queued desktop want BUSY got %s (%s)", code, raw)
	}

	// Z 带 --wait 排到 Y 之后。
	zDone := make(chan []byte, 1)
	go func() {
		zDone <- postAcquire(t, h.url, z, map[string]any{"device": "mac1", "resources": []string{"browser:webbridge:personal"}, "wait_seconds": 20})
	}()
	waitFor(t, "z queues behind y", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 2
	})

	// X 归还后 Y 拿到桌面；Z 被桌面互斥继续拦住。
	h.do(t, x, "POST", "/v1/leases/release", map[string]string{"lease_id": xID}, http.StatusOK)
	yRaw := <-yDone
	if !bytes.Contains(yRaw, []byte(`"desktop:agent-desktop"`)) {
		t.Fatalf("y want desktop after x releases, got %s", yRaw)
	}
	waitFor(t, "z still queued behind desktop holder", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})
	// Y 归还桌面后才轮到 Z。
	var yID struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(yRaw, &yID); err != nil {
		t.Fatal(err)
	}
	h.do(t, y, "POST", "/v1/leases/release", map[string]string{"lease_id": yID.LeaseID}, http.StatusOK)
	zRaw := <-zDone
	if !bytes.Contains(zRaw, []byte(`"browser:webbridge:personal"`)) {
		t.Fatalf("z want browser:webbridge:personal after y releases, got %s", zRaw)
	}
}

func TestNoMatchAndBusyForSelector(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	// 全忙：同资源第二个申请者。
	b := h.createAgent(t, "mac1:echo")
	raw := acquireBody(t, h, b, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("all busy want BUSY got %s (%s)", code, raw)
	}
}

// TestImplicitRenewKeepsExplicitExpiry 锁死 #500：显式 renew --ttl 1h 之后，工具
// 调用、无参 renew、只加资源的 extend 都是隐式续期，不得把到期点拉回
// now+基准 TTL。经真实 HTTP 入口与真实节点推送断言三处一致：响应 expires_at、
// 持久 expires_at、推给节点的 lease_update grant 剩余秒数；过了原 15 分钟窗口
// 且未到显式期限时清扫不回收。反向锁死未变的语义：显式更短的续期照常缩短，
// 隐式续期不越过创建起 4 小时上限。把 lease.Renew 改回无条件写 now+ttl，
// implicit 三个子用例变红；去掉上限钳制，hard cap 子用例变红。
func TestImplicitRenewKeepsExplicitExpiry(t *testing.T) {
	type scene struct {
		h      *harness
		clock  *stepClock
		node   *fakeNodeConn
		p      *framePump
		agent  string
		handle string
		t0     time.Time // 租约创建时刻
	}
	// setup：受控时钟的网关 + 真实协议帧往返的假节点，持有默认 TTL 的 echo 租约。
	setup := func(t *testing.T) *scene {
		t.Helper()
		clock := newStepClock()
		h := startGatewayClock(t, clock)
		node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo", lease.ResourceFS: "fs"})
		p := startFramePump(t, node)
		agent := h.createAgent(t, "mac1:echo", "mac1:"+lease.ResourceFS)
		handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
		if grant := p.readFrame(t, "acquire grant"); grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" || grant.Lease == nil || grant.Lease.RemainingSeconds != 900 {
			t.Fatalf("acquire grant=%+v lease=%+v", grant, grant.Lease)
		}
		return &scene{h: h, clock: clock, node: node, p: p, agent: agent, handle: handle, t0: clock.Now()}
	}
	// storedExpiry 读持久到期点；已标待回收即失败。
	storedExpiry := func(t *testing.T, s *scene) int64 {
		t.Helper()
		var stored int64
		var pending bool
		if err := s.h.g.db.QueryRow(`SELECT expires_at, reclaim_pending_at IS NOT NULL FROM leases WHERE id = ?`, leaseRawID(s.handle)).Scan(&stored, &pending); err != nil {
			t.Fatal(err)
		}
		if pending {
			t.Fatalf("lease %s must not be pending reclaim", leaseRawID(s.handle))
		}
		return stored
	}
	// leaseExpiry 解析租约响应里的 expires_at；响应带 reclaim_pending 即失败。
	leaseExpiry := func(t *testing.T, raw []byte) int64 {
		t.Helper()
		var out struct {
			ExpiresAt      int64 `json:"expires_at"`
			ReclaimPending bool  `json:"reclaim_pending"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if out.ReclaimPending {
			t.Fatalf("lease must not be pending reclaim: %s", raw)
		}
		return out.ExpiresAt
	}
	// postLease 发租约请求，返回响应 expires_at。
	postLease := func(t *testing.T, s *scene, path string, body map[string]any) int64 {
		t.Helper()
		return leaseExpiry(t, s.h.do(t, s.agent, "POST", path, body, http.StatusOK))
	}
	// view 返回一次操作后的三处到期点（绝对 Unix 秒）：HTTP 响应 expires_at（响应
	// 不含租约字段时为 0）、持久 expires_at、推给节点的 lease_update grant 的
	// now+剩余秒数。受控时钟只在测试协程推进，三处逐秒可比。
	view := func(t *testing.T, s *scene, responseExpires int64) [3]int64 {
		t.Helper()
		stored := storedExpiry(t, s)
		frame := s.p.readFrame(t, "lease_update after operation")
		if frame.Type != proto.WSLeaseUpdate || frame.Op != "grant" || frame.Lease == nil || frame.Lease.ID != leaseRawID(s.handle) {
			t.Fatalf("frame=%+v want grant lease_update for %s", frame, leaseRawID(s.handle))
		}
		return [3]int64{responseExpires, stored, s.clock.Now().Unix() + frame.Lease.RemainingSeconds}
	}
	// wantExpiry 断言给出的每一处到期点都等于 want。
	wantExpiry := func(t *testing.T, what string, want int64, got ...int64) {
		t.Helper()
		for _, g := range got {
			if g != want {
				t.Fatalf("%s: expiry views=%v want all %d", what, got, want)
			}
		}
	}
	// explicitRenew：走真实入口显式续 ttlSeconds，断言三处一致，返回新到期点。
	explicitRenew := func(t *testing.T, s *scene, ttlSeconds int64) int64 {
		t.Helper()
		want := s.clock.Now().Add(time.Duration(ttlSeconds) * time.Second).Unix()
		got := view(t, s, postLease(t, s, "/v1/leases/renew", map[string]any{"lease_id": s.handle, "ttl_seconds": ttlSeconds}))
		wantExpiry(t, "explicit renew", want, got[:]...)
		return want
	}
	impacts := []struct {
		name string
		// do 发起隐式续期，返回响应 expires_at（响应不含租约字段时返回 0）。
		do func(t *testing.T, s *scene) int64
		// settle 处理 lease_update 之后的收尾帧（下发帧及其回执）。
		settle func(t *testing.T, s *scene)
	}{
		{name: "tool call", do: func(t *testing.T, s *scene) int64 {
			s.h.do(t, s.agent, "POST", "/v1/calls", map[string]any{
				"call_id": "c_implicit", "lease_id": s.handle, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{"m":"x"}`), "wait": false,
			}, http.StatusOK)
			return 0
		}, settle: func(t *testing.T, s *scene) {
			call := s.p.readFrame(t, "call dispatch")
			if call.Type != "call" || call.LeaseID != leaseRawID(s.handle) || call.DispatchID == "" {
				t.Fatalf("call dispatch=%+v", call)
			}
			s.node.send(t, proto.WSMessage{Type: proto.WSCallResult, DispatchID: call.DispatchID, Status: proto.CallSucceeded})
			if ack := s.p.readFrame(t, "call result ack"); ack.Type != proto.WSCallResultAck || ack.DispatchID != call.DispatchID {
				t.Fatalf("call result ack=%+v", ack)
			}
		}},
		{name: "renew without ttl", do: func(t *testing.T, s *scene) int64 {
			return postLease(t, s, "/v1/leases/renew", map[string]any{"lease_id": s.handle})
		}},
		{name: "extend adding resource only", do: func(t *testing.T, s *scene) int64 {
			return postLease(t, s, "/v1/leases/extend", map[string]any{"lease_id": s.handle, "add_resources": []string{lease.ResourceFS}})
		}},
	}
	for _, tc := range impacts {
		t.Run(tc.name, func(t *testing.T) {
			s := setup(t)
			want := explicitRenew(t, s, 3600)
			s.clock.Add(time.Minute)
			got := view(t, s, tc.do(t, s))
			wantExpiry(t, "implicit "+tc.name, want, got[1], got[2])
			if tc.settle != nil {
				tc.settle(t, s)
			}
			// 过了原 15 分钟窗口（也过了回退后的 now+15m），未到显式期限：清扫不回收，
			// 节点收不到 release/reclaim，持有者句柄照常可用。
			s.clock.Add(20 * time.Minute)
			s.h.g.sweepExpiredNow()
			wantExpiry(t, "stored expiry after sweep", want, storedExpiry(t, s))
			// Pong 之前的帧一定已由读泵交付：屏障之后通道仍空即清扫没有推帧，不靠固定窗口。
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := s.node.conn.Ping(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case frame, ok := <-s.p.frames:
				if ok {
					t.Fatalf("sweep pushed unexpected frame: %+v", frame)
				}
				t.Fatal("node connection closed")
			default:
			}
			wantExpiry(t, "holder view after sweep", want, leaseExpiry(t, s.h.do(t, s.agent, "GET", "/v1/leases/"+s.handle, nil, http.StatusOK)))
		})
	}
	// 对照：没有更晚的显式到期时，隐式续期照常滑动延长（T0+10m 无参续期 → T0+25m）。
	t.Run("implicit renew still extends without explicit expiry", func(t *testing.T) {
		s := setup(t)
		s.clock.Add(10 * time.Minute)
		got := view(t, s, postLease(t, s, "/v1/leases/renew", map[string]any{"lease_id": s.handle}))
		wantExpiry(t, "implicit sliding renew", s.clock.Now().Add(lease.DefaultTTL).Unix(), got[:]...)
	})
	// 反向：显式更短的续期照常缩短，不受「不回退」保护。
	t.Run("explicit shorter renew shrinks", func(t *testing.T) {
		s := setup(t)
		explicitRenew(t, s, 3600)
		s.clock.Add(time.Minute)
		explicitRenew(t, s, 60)
	})
	// 反向：隐式续期不越过创建起 4 小时上限；到点照常被清扫回收。
	t.Run("implicit renew stays under hard cap", func(t *testing.T) {
		s := setup(t)
		s.clock.Add(time.Minute)
		explicitRenew(t, s, 14100)     // 到期点 T0+3h56m
		s.clock.Add(229 * time.Minute) // T0+3h50m：now+15m 越过上限，到期点钳制在创建起 4 小时
		got := view(t, s, postLease(t, s, "/v1/leases/renew", map[string]any{"lease_id": s.handle}))
		wantExpiry(t, "implicit renew at hard cap", s.t0.Add(lease.HardCap).Unix(), got[:]...)
		s.clock.Add(31 * time.Minute) // 过上限
		s.h.g.sweepExpiredNow()
		var pending bool
		if err := s.h.g.db.QueryRow(`SELECT reclaim_pending_at IS NOT NULL FROM leases WHERE id = ?`, leaseRawID(s.handle)).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if !pending {
			t.Fatal("lease past the hard cap must be swept")
		}
		if release := s.p.readFrame(t, "release after hard cap"); release.Type != proto.WSLeaseUpdate || release.Op != "release" {
			t.Fatalf("frame=%+v want release lease_update", release)
		}
	})
}
