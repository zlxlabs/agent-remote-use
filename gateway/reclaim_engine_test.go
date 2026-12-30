package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func captureWSClient(t *testing.T, h *harness, device string) *websocket.Conn {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _ := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		accepted <- conn
	}))
	client, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	serverConn := <-accepted
	if serverConn == nil {
		t.Fatal("websocket accept failed")
	}
	sess := &wsSession{conn: serverConn, device: device}
	h.g.mu.Lock()
	h.g.conns[device] = sess
	h.g.mu.Unlock()
	t.Cleanup(func() {
		h.g.mu.Lock()
		if h.g.conns[device] == sess {
			delete(h.g.conns, device)
		}
		h.g.mu.Unlock()
		_ = serverConn.CloseNow()
		_ = client.CloseNow()
		server.Close()
	})
	return client
}

func readWSMessage(t *testing.T, conn *websocket.Conn) proto.WSMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, payload, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageText {
		t.Fatalf("websocket read type=%v err=%v", typ, err)
	}
	var msg proto.WSMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatalf("decode websocket message: %v", err)
	}
	return msg
}

func assertLeaseResources(t *testing.T, got, want []string) {
	t.Helper()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("lease_resources=%v want %v", got, want)
	}
}

func TestReleaseAndExpiryWireReclaimLeaseResources(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "release"
		if expired {
			name = "expiry"
		}
		t.Run(name, func(t *testing.T) {
			h := startGateway(t)
			h.addDevice(t, "mac1")
			if err := h.g.setDeviceStatus("mac1", proto.DeviceOnline, "1", "boot_test"); err != nil {
				t.Fatal(err)
			}
			h.declareResources(t, "mac1", "echo", "browser:webbridge:work")
			agent := h.createAgent(t, "mac1:echo", "mac1:browser:webbridge:work")
			leaseID := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
				"device": "mac1", "resources": []string{"echo", "browser:webbridge:work"},
			}, http.StatusOK))
			client := captureWSClient(t, h, "mac1")
			if expired {
				if _, err := h.g.db.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`, h.g.clock.Now().Unix()-1, leaseRawID(leaseID)); err != nil {
					t.Fatal(err)
				}
				h.g.sweepExpiredNow()
			} else {
				h.do(t, agent, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseID}, http.StatusOK)
			}

			update := readWSMessage(t, client)
			if update.Type != proto.WSLeaseUpdate || update.Op != "release" {
				t.Fatalf("first message=%+v want release lease_update", update)
			}
			reclaim := readWSMessage(t, client)
			if reclaim.Type != proto.WSReclaim || reclaim.LeaseID != leaseRawID(leaseID) {
				t.Fatalf("reclaim message=%+v", reclaim)
			}
			assertLeaseResources(t, reclaim.LeaseResources, []string{"echo", "browser:webbridge:work"})
			if len(reclaim.Resources) != 0 {
				t.Fatalf("full reclaim Resources=%v want nil", reclaim.Resources)
			}
		})
	}
}

type declaredTestInvoker struct {
	node.Invoker
	declaration proto.AdapterDecl
}

func (d declaredTestInvoker) Decl() proto.AdapterDecl { return d.declaration }

func testInvokersWithDeclarations(g *Gateway, adapters map[string]node.Invoker) map[string]node.Invoker {
	declared := make(map[string]node.Invoker, len(adapters))
	for resource, inv := range adapters {
		if _, ok := inv.(interface{ Decl() proto.AdapterDecl }); ok {
			declared[resource] = inv
			continue
		}
		for _, decl := range g.decls {
			if declarationResourceMatches(decl.Resource, resource) {
				declared[resource] = declaredTestInvoker{Invoker: inv, declaration: decl}
				break
			}
		}
	}
	return declared
}

type slowInv struct {
	enter chan struct{}
	rel   chan struct{}
	mu    sync.Mutex
	calls int
}

func (s *slowInv) Invoke(string, []byte) ([]byte, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	s.enter <- struct{}{}
	<-s.rel
	return []byte(`{"n":1}`), nil
}

func (s *slowInv) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// runNodeCustom 用自定义适配器/探针启动节点实例。
func runNodeCustom(t *testing.T, h *harness, name, nodeTok string, adapters map[string]node.Invoker, probe *node.Probe) context.CancelFunc {
	t.Helper()
	connected := make(chan struct{}, 4)
	n, err := node.New(node.Config{
		GatewayURL: h.url,
		Token:      nodeTok,
		Device:     name,
		Adapters:   testInvokersWithDeclarations(h.g, adapters),
		Probe:      probe,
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

// 反例 8 + 17（断线分支）：断线时在途调用返回 RESULT_UNKNOWN，不被重发
// （假上游调用次数为 1）；RESULT_UNKNOWN 不是终态，节点上报后变成真实结果。
func TestCallTimeoutUnknownNotResent(t *testing.T) {
	h := startGateway(t)
	h.g.callTimeout = 300 * time.Millisecond
	nodeTok := h.addDevice(t, "mac1")
	slow := &slowInv{enter: make(chan struct{}, 1), rel: make(chan struct{})}
	runNodeCustom(t, h, "mac1", nodeTok, map[string]node.Invoker{"echo": slow}, nil)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 120}, http.StatusOK))

	body := map[string]any{
		"call_id": "c_disc", "lease_id": l, "resource": "echo", "tool": "echo",
		"params": json.RawMessage(`{"m":"x"}`),
	}
	raw := h.do(t, a, "POST", "/v1/calls", body, http.StatusOK)
	var resp struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != proto.CallUnknown {
		t.Fatalf("want RESULT_UNKNOWN got %s (%s)", resp.Status, raw)
	}
	if slow.count() != 1 {
		t.Fatalf("upstream invoked %d times, want 1", slow.count())
	}

	// 同一调用 ID 重复提交：走去重记录，不重发（调用次数仍为 1）。
	raw = h.do(t, a, "POST", "/v1/calls", body, http.StatusOK)
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Status != proto.CallUnknown || slow.count() != 1 {
		t.Fatalf("resend changed outcome: status=%s calls=%d", resp.Status, slow.count())
	}

	// RESULT_UNKNOWN 不是终态：上游返回后结果落库，call result 变真实结果。
	close(slow.rel)
	waitFor(t, "call row recovers to SUCCEEDED", func() bool {
		var status string
		if err := h.g.db.QueryRow(`SELECT status FROM calls WHERE token_id = (SELECT id FROM tokens WHERE kind='agent' LIMIT 1) AND call_id = 'c_disc'`).Scan(&status); err != nil {
			return false
		}
		return status == proto.CallSucceeded
	})
	raw = h.do(t, a, "GET", "/v1/calls/c_disc", nil, http.StatusOK)
	var got struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != proto.CallSucceeded || len(got.Result) == 0 {
		t.Fatalf("call result want SUCCEEDED with result, got %s", raw)
	}
}

// 节点重启（启动 ID 变更）：活跃租约判丢失走非正常回收；
// RESULT_UNKNOWN 因节点缓存丢失定为终态 LOST；资源恢复可用。
func TestBootChangeMarksLostAndRecovers(t *testing.T) {
	h := startGateway(t)
	h.g.callTimeout = 300 * time.Millisecond
	nodeTok := h.addDevice(t, "mac1")
	slow := &slowInv{enter: make(chan struct{}, 1), rel: make(chan struct{})}
	stopNode := runNodeCustom(t, h, "mac1", nodeTok, map[string]node.Invoker{"echo": slow}, nil)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))

	// 在途调用期间节点消失：RESULT_UNKNOWN，租约仍进行中。
	done := make(chan []byte, 1)
	go func() {
		done <- postCall(t, h.url, a, map[string]any{
			"call_id": "c_lost", "lease_id": l, "resource": "echo", "tool": "echo",
			"params": json.RawMessage(`{}`),
		})
	}()
	<-slow.enter
	stopNode()
	select {
	case raw := <-done:
		var resp struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Status != proto.CallUnknown {
			t.Fatalf("after node death want RESULT_UNKNOWN got %s", raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("call did not return RESULT_UNKNOWN")
	}

	// 节点重启：新启动 ID。网关判丢失、补发回收；缓存随进程丢失，LOST。
	runNodeCustom(t, h, "mac1", nodeTok, map[string]node.Invoker{"echo": &echo.Adapter{}}, nil)
	waitFor(t, "lease reclaimed after boot change", func() bool {
		var pending any
		var reason string
		if err := h.g.db.QueryRow(`SELECT reclaim_pending_at, reclaim_reason FROM leases WHERE id = ?`, leaseRawID(l)).Scan(&pending, &reason); err != nil {
			return false
		}
		// 回收完成后 pending 清空；回收前 reason=restart。
		return pending == nil || reason == proto.ReclaimRestart
	})
	waitResourceClean(t, h, "mac1", "echo")
	var status string
	if err := h.g.db.QueryRow(`SELECT status FROM calls WHERE call_id = 'c_lost'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != proto.LOST {
		t.Fatalf("call after node restart want LOST got %s", status)
	}
}

// 强制回收（admin lease revoke）走同一回收序列：echo 资源恢复可用，
// 桌面资源即使各步成功也进隔离（设计）。
func TestRevokeForcesReclaim(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	h.declareResources(t, "mac1", "desktop:agent-desktop", "browser:webbridge:work")
	admin := h.admin
	a := h.createAgent(t, "mac1:echo", "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work")

	le := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))
	raw := h.do(t, admin, "POST", "/v1/admin/leases/revoke", map[string]string{"lease_id": leaseRawID(le)}, http.StatusOK)
	if !bytes.Contains(raw, []byte(`"reclaim_pending":true`)) {
		t.Fatalf("revoke should mark pending reclaim, got %s", raw)
	}
	// 回收完成后 pending 清空、资源恢复可用、重新可授。
	waitFor(t, "revoke reclaim completes", func() bool {
		var pending any
		_ = h.g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = ?`, leaseRawID(le)).Scan(&pending)
		return pending == nil
	})
	l2 := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300, "wait_seconds": 30}, http.StatusOK))
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l2}, http.StatusOK)

	// 桌面资源：强制回收成功也隔离（l2 归还的 echo 可能仍在 draining，
	// 桌面与其互斥，--wait 排队等解除）。
	ld := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "desktop:agent-desktop", "ttl_seconds": 300, "wait_seconds": 30}, http.StatusOK))
	h.do(t, admin, "POST", "/v1/admin/leases/revoke", map[string]string{"lease_id": leaseRawID(ld)}, http.StatusOK)
	waitFor(t, "desktop quarantined after revoke", func() bool {
		states, err := h.g.loadResourceStates()
		if err != nil {
			return false
		}
		for _, s := range states {
			if s.Device == "mac1" && s.Resource == "desktop:agent-desktop" && s.State == "quarantined" {
				return true
			}
		}
		return false
	})
	// 桌面隔离延续互斥：浏览器申请立即 DEVICE_UNAVAILABLE（反例 26）。
	raw = acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resource": "browser:webbridge:work"}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("desktop quarantined -> browser want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
}

// aru admin device clear：重跑清理与健康检查后放回可用；离线设备跳过并列出。
func TestDeviceClearRestoresQuarantined(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	h.addDevice(t, "mac2")
	admin := h.admin
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', 'desktop:agent-desktop', 'quarantined', 0)`); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
	var out struct {
		Cleared []map[string]any `json:"cleared"`
		Pending []struct {
			Device    string   `json:"device"`
			Resources []string `json:"resources"`
		} `json:"pending"`
		Skipped []map[string]any `json:"skipped"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	// 节点结果是异步回报的：下发后未回前只能报 pending，不能提前 claim cleared。
	if len(out.Pending) != 1 || len(out.Pending[0].Resources) != 1 || out.Pending[0].Resources[0] != "desktop:agent-desktop" {
		t.Fatalf("clear pending=%+v cleared=%+v skipped=%+v", out.Pending, out.Cleared, out.Skipped)
	}
	waitResourceClean(t, h, "mac1", "desktop:agent-desktop")

	// 离线设备跳过并列出。
	raw = h.do(t, admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac2"}, http.StatusOK)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Skipped) != 1 || out.Skipped[0]["device"] != "mac2" {
		t.Fatalf("offline device want skipped, got %+v", out.Skipped)
	}
}

// 健康检查因设备级原因失败停在 draining；设备恢复后自动重跑并放回。
func TestHealthDrainingRevalidatedOnRecover(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	var locked atomic.Bool
	probe := &node.Probe{Locked: func() (bool, error) { return locked.Load(), nil }}
	ticks := make(chan struct{})
	connected := make(chan struct{}, 4)
	n, err := node.New(node.Config{
		GatewayURL:  h.url,
		Token:       nodeTok,
		Device:      "mac1",
		Adapters:    map[string]node.Invoker{"echo": &echo.Adapter{}},
		Probe:       probe,
		Connected:   connected,
		StatusTicks: ticks,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not connect")
	}
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))

	// 锁屏后归还：回收序列健康检查失败，资源停 draining。
	locked.Store(true)
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	waitFor(t, "resource draining on locked health check", func() bool {
		states, err := h.g.loadResourceStates()
		if err != nil {
			return false
		}
		for _, s := range states {
			if s.Device == "mac1" && s.Resource == "echo" && s.State == "draining" {
				return true
			}
		}
		return false
	})

	// 设备恢复（解锁）上报 online：自动重跑，通过后放回可用。
	locked.Store(false)
	ticks <- struct{}{}
	waitResourceClean(t, h, "mac1", "echo")
}

func TestPendingReclaimWithoutReasonQuarantines(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	a := h.createAgent(t, "mac1:echo")
	leaseID := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	markLeasePending(t, h, leaseRawID(leaseID), "")

	if f := node.readFrame(t, "acquire grant"); f.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", f)
	}

	// 重连（同 boot）：reason 丢失的待回收不出帧，资源直接隔离。
	_ = node.conn.Close(websocket.StatusGoingAway, "reconnect")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	node2 := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	node2.expectSilence(t, "missing reclaim reason must not dispatch a recovery instruction")
	assertResourceQuarantined(t, h, "mac1", "echo")

	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, LeaseID: leaseRawID(leaseID), Device: "mac1",
		Op: proto.ReclaimExpired, Status: proto.ReclaimOK,
	})
	assertResourceQuarantined(t, h, "mac1", "echo")
	var pending any
	var reason string
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at, reclaim_reason FROM leases WHERE id = ?`, leaseRawID(leaseID)).Scan(&pending, &reason); err != nil {
		t.Fatal(err)
	}
	if pending == nil || reason != "" {
		t.Fatalf("missing-reason reclaim must remain pending and unchanged: pending=%v reason=%q", pending, reason)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET reclaim_reason = ? WHERE id = ?`, proto.ReclaimExpired, leaseRawID(leaseID)); err != nil {
		t.Fatal(err)
	}
	// reason 补上后再重连：hello 补发回收帧，LeaseResources 携带全部资源。
	_ = node2.conn.Close(websocket.StatusGoingAway, "reconnect")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	node3 := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	frame := node3.readFrame(t, "hello resumed reclaim")
	if frame.Type != proto.WSReclaim || frame.LeaseID != leaseRawID(leaseID) || frame.Reason != proto.ReclaimExpired ||
		len(frame.LeaseResources) != 1 || frame.LeaseResources[0] != "echo" {
		t.Fatalf("reconciled reclaim=%+v want reclaim for %s reason=%s lease_resources=[echo]", frame, leaseRawID(leaseID), proto.ReclaimExpired)
	}
}

func assertResourceQuarantined(t *testing.T, h *harness, device, resource string) {
	t.Helper()
	var state string
	if err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, device, resource).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "quarantined" {
		t.Fatalf("resource %s/%s state=%q want quarantined", device, resource, state)
	}
}

// 节点上报未知设备状态被拒绝，不覆盖既有状态（PR#5 收口）。
func TestUnknownDeviceStatusRejected(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	if err := h.g.setDeviceStatus("mac1", proto.DeviceOnline, "1", "boot_x"); err != nil {
		t.Fatal(err)
	}
	h.g.mu.Lock()
	err := h.g.persistReportedDeviceStatusLocked("mac1", "zombie", "", h.g.clock.Now().Unix())
	h.g.mu.Unlock()
	if err == nil {
		t.Fatal("unknown status must be rejected")
	}
	if err := reportDeviceStatus(h.g, "mac1", "zombie", ""); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("report rejected with %v, want BAD_REQUEST", err)
	}
	var status string
	if err := h.g.db.QueryRow(`SELECT status FROM devices WHERE name='mac1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != proto.DeviceOnline {
		t.Fatalf("rejected status must not be stored, got %s", status)
	}
}

// aru status 展示资源层状态。
func TestStatusShowsResourceStates(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', 'desktop:agent-desktop', 'quarantined', 0)`); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	var out struct {
		Devices []struct {
			Name      string `json:"name"`
			Resources []struct {
				Resource string `json:"resource"`
				State    string `json:"state"`
			} `json:"resources"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range out.Devices {
		if d.Name != "mac1" {
			continue
		}
		for _, r := range d.Resources {
			if r.Resource == "desktop:agent-desktop" && r.State == "quarantined" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("status must show resource states, got %s", raw)
	}
}

func postCall(t *testing.T, url, token string, body map[string]any) []byte {
	t.Helper()
	reqBody, err := json.Marshal(body)
	if err != nil {
		return []byte(err.Error())
	}
	req, err := http.NewRequest("POST", url+"/v1/calls", bytes.NewReader(reqBody))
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

// waitResourceClean 断言资源脱离 draining/quarantined（回收/clear 序列完成）。
// 无状态行即 available；boot 对账与 device clear 场景用它验证恢复事实。
func waitResourceClean(t *testing.T, h *harness, device, resource string) {
	t.Helper()
	waitFor(t, "resource "+resource+" clean on "+device, func() bool {
		states, err := h.g.loadResourceStates()
		if err != nil {
			return false
		}
		for _, s := range states {
			if s.Device == device && s.Resource == resource {
				return false
			}
		}
		return true
	})
}

func TestWriteQuarantinedPersistence(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")

	t.Run("keeps since", func(t *testing.T) {
		h.g.clock = lease.Frozen{T: time.Unix(1_700_000_000, 0)}
		if err := h.g.writeQuarantined("mac1", "desktop:agent-desktop", proto.ReclaimRestart, "lse_1", "", false); err != nil {
			t.Fatal(err)
		}
		var since1 int64
		if err := h.g.db.QueryRow(`SELECT since FROM resource_states WHERE device=? AND resource=?`, "mac1", "desktop:agent-desktop").Scan(&since1); err != nil {
			t.Fatal(err)
		}
		if since1 != 1_700_000_000 {
			t.Fatalf("since=%d", since1)
		}
		h.g.clock = lease.Frozen{T: time.Unix(1_700_000_100, 0)}
		if err := h.g.writeQuarantined("mac1", "desktop:agent-desktop", proto.ReclaimRestart, "lse_1", "", false); err != nil {
			t.Fatal(err)
		}
		var since2, updated int64
		if err := h.g.db.QueryRow(`SELECT since, updated_at FROM resource_states WHERE device=? AND resource=?`, "mac1", "desktop:agent-desktop").Scan(&since2, &updated); err != nil {
			t.Fatal(err)
		}
		if since2 != since1 {
			t.Fatalf("since refreshed %d -> %d", since1, since2)
		}
		if updated != 1_700_000_100 {
			t.Fatalf("updated_at=%d want advanced", updated)
		}
	})

	t.Run("onlyIfDraining", func(t *testing.T) {
		if err := h.g.writeQuarantined("mac1", "echo", quarantineReclaimFailed, "lse_2", "x", true); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM resource_states WHERE device=? AND resource=?`, "mac1", "echo").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatal("onlyIfDraining must not insert")
		}
		if err := h.g.setResourceState("mac1", "echo", lease.StateDraining); err != nil {
			t.Fatal(err)
		}
		if err := h.g.writeQuarantined("mac1", "echo", quarantineReclaimFailed, "lse_2", "x", true); err != nil {
			t.Fatal(err)
		}
		var state, reason string
		if err := h.g.db.QueryRow(`SELECT state, reason FROM resource_states WHERE device=? AND resource=?`, "mac1", "echo").Scan(&state, &reason); err != nil {
			t.Fatal(err)
		}
		if state != lease.StateQuarantined || reason != quarantineReclaimFailed {
			t.Fatalf("state=%s reason=%s", state, reason)
		}
	})

	t.Run("empty reason fails", func(t *testing.T) {
		if err := h.g.writeQuarantined("mac1", "exec", "", "lse_3", "", false); err == nil {
			t.Fatal("empty reason must fail")
		}
	})

	t.Run("utf8 detail", func(t *testing.T) {
		prefix := strings.Repeat("a", 199)
		if err := h.g.writeQuarantined("mac1", "browser:webbridge:work", quarantineReclaimFailed, "lse_4", prefix+"检查失败", false); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := h.g.db.QueryRow(`SELECT detail FROM resource_states WHERE device=? AND resource=?`, "mac1", "browser:webbridge:work").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if len(got) > 200 || !utf8.ValidString(got) {
			t.Fatalf("detail len=%d valid=%t %q", len(got), utf8.ValidString(got), got)
		}
		if got != prefix {
			t.Fatalf("detail=%q want ASCII prefix without partial rune", got)
		}
	})
}

func TestWriteQuarantinedLogsOnDBError(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	h.g.stopSweeper()
	h.g.stopHeartbeat()
	if err := h.g.db.Close(); err != nil {
		t.Fatal(err)
	}
	err := h.g.writeQuarantined("mac1", "echo", quarantineReclaimFailed, "lse_x", "boom", false)
	if err == nil {
		t.Fatal("closed db must fail")
	}
	got := buf.String()
	if !strings.Contains(got, "quarantine-write-failed") {
		t.Fatalf("log=%q want quarantine-write-failed", got)
	}
	if !strings.Contains(got, "lease_id=lse_x") || !strings.Contains(got, "device=mac1") {
		t.Fatalf("log=%q want lease_id and device", got)
	}
}
