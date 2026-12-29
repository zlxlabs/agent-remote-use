package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// fakeNodeConn 是直连网关 WS 的假节点：真实协议帧往返，断言网关实际发出的帧。
type fakeNodeConn struct {
	conn      *websocket.Conn
	reclaimID string
	mu        sync.Mutex
	commands  map[string][]string
	seq       int64
}

func dialFakeNode(t *testing.T, h *harness, device, token string, adapters map[string]string) *fakeNodeConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	hello := encodeTestHello(t, h.g, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device, InflightDispatchIDs: []string{},
		BootID: "boot_inflight", ResourceAdapters: adapters,
	})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil || reply.Type != "hello_ok" {
		t.Fatalf("hello reply=%s decode=%v, want hello_ok", data, err)
	}
	return &fakeNodeConn{conn: conn}
}

func (f *fakeNodeConn) send(t *testing.T, msg proto.WSMessage) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.mu.Lock()
	if msg.Type == proto.WSReclaimResult && msg.ErrorCode == "" && msg.ResourceVerdicts == nil {
		// The peer fixture produces a v6 result from the command it received.
		// Tests of malformed wire frames should write raw bytes instead.
		targets := f.commands[msg.ReclaimID]
		if len(targets) == 0 {
			f.mu.Unlock()
			t.Fatalf("no recorded reclaim command for result %s", msg.ReclaimID)
		}
		f.seq++
		msg.ResourceVerdicts = readyVerdicts(f.seq, targets...)
		for i, v := range msg.ResourceVerdicts {
			if msg.Status == proto.ReclaimQuarantine || slices.Contains(msg.FailedResources, v.Resource) {
				msg.ResourceVerdicts[i] = failedVerdict(f.seq, v.Resource, msg.Error)
			}
		}
	}
	for _, v := range msg.ResourceVerdicts {
		f.seq = max(f.seq, v.Seq)
	}
	for _, r := range msg.ResourceReadiness {
		f.seq = max(f.seq, r.Seq)
	}
	f.mu.Unlock()
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeNodeConn) readFrame(t *testing.T, desc string) proto.WSMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, payload, err := f.conn.Read(ctx)
	if err != nil {
		t.Fatalf("%s: no frame from gateway: %v", desc, err)
	}
	var msg proto.WSMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatalf("%s: decode frame %s: %v", desc, payload, err)
	}
	f.recordCommand(msg)
	return msg
}

func (f *fakeNodeConn) recordCommand(msg proto.WSMessage) {
	if msg.Type != proto.WSReclaim && msg.Type != proto.WSReclaimClear {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commands == nil {
		f.commands = make(map[string][]string)
	}
	targets := msg.Resources
	if len(targets) == 0 {
		targets = msg.LeaseResources
	}
	f.commands[msg.ReclaimID] = targets
}

// expectSilenceFor 是带窗口的负读：期望窗口内无帧，读到帧即失败。
func (f *fakeNodeConn) expectSilenceFor(t *testing.T, window time.Duration, desc string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), window)
	defer cancel()
	_, payload, err := f.conn.Read(ctx)
	if err == nil {
		t.Fatalf("%s: want no frame, got %s", desc, payload)
	}
}

// expectSilence 断言屏障同步点之后网关不再发帧：回收/重验在飞时，状态上报
// 不得触发新的 reclaim_clear 下发。
func (f *fakeNodeConn) expectSilence(t *testing.T, desc string) {
	t.Helper()
	f.expectSilenceFor(t, 300*time.Millisecond, desc)
}

// sendStatusBarrier 用 readLoop 的串行处理做同步：屏障状态落到 devices 表时，
// 先前的帧（含其触发的下发写帧）都已处理完，不靠 sleep。
func (f *fakeNodeConn) sendStatusBarrier(t *testing.T, h *harness, device string) {
	t.Helper()
	f.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "barrier"})
	waitStatus(t, h, h.admin, device, proto.DeviceLocked)
}

// setupReleaseInFlight 建立部分归还回收已下发、未回结果的现场；echo 仍归持有者。
func setupReleaseInFlight(t *testing.T, h *harness, token string) (agent, leaseID string, node *fakeNodeConn) {
	t.Helper()
	node = dialFakeNode(t, h, "mac1", token, map[string]string{"browser:webbridge:work": "webbridge", "echo": "echo"})
	agent = h.createAgent(t, "mac1:browser:webbridge:work", "mac1:echo")
	leaseID = leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resources": []string{"browser:webbridge:work", "echo"}, "ttl_seconds": 300,
	}, http.StatusOK))
	grant := node.readFrame(t, "acquire lease_update")
	if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" {
		t.Fatalf("first frame=%+v want grant lease_update", grant)
	}
	h.do(t, agent, "POST", "/v1/leases/release", map[string]string{
		"lease_id": leaseID, "resource": "browser:webbridge:work",
	}, http.StatusOK)
	grantRel := node.readFrame(t, "partial release lease_update")
	if grantRel.Type != proto.WSLeaseUpdate || grantRel.Op != "grant" {
		t.Fatalf("second frame=%+v want grant lease_update, got %+v", grantRel, grantRel)
	}
	reclaim := node.readFrame(t, "partial release reclaim")
	if reclaim.Type != proto.WSReclaim || reclaim.LeaseID != leaseRawID(leaseID) ||
		!slices.Equal(reclaim.Resources, []string{"browser:webbridge:work"}) {
		t.Fatalf("third frame=%+v want reclaim [browser:webbridge:work] for %s", reclaim, leaseRawID(leaseID))
	}
	node.reclaimID = reclaim.ReclaimID
	return agent, leaseID, node
}

// advanceToRevalidateInFlight 推进到重验已下发、结果未回：归还回收回
// draining 结果（设备级失败），设备恢复后重验的 reclaim_clear 已被节点读走。
func advanceToRevalidateInFlight(t *testing.T, h *harness, token string) (agent, leaseID string, node *fakeNodeConn) {
	t.Helper()
	agent, leaseID, node = setupReleaseInFlight(t, h, token)
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"browser:webbridge:work"},
		Status: proto.ReclaimDraining, Error: "health check: locked",
		ReclaimID: node.reclaimID, ResourceVerdicts: readyVerdicts(1, "browser:webbridge:work"),
	})
	// draining 结果处理完即由 defer 补发重验（设备 online）：帧到达即
	// 「处理完成 + 补发完成」的同步点。不再等登记解除——补发的 reclaim_clear
	// 下发时登记已更新为重验在飞。
	clear := node.readFrame(t, "revalidate dispatched on draining result")
	if clear.Type != proto.WSReclaimClear || clear.Op != proto.ReclaimRevalidate ||
		!slices.Equal(clear.Resources, []string{"browser:webbridge:work"}) {
		t.Fatalf("revalidate dispatch=%+v want reclaim_clear revalidate [browser:webbridge:work]", clear)
	}
	node.reclaimID = clear.ReclaimID
	assertResourceState(t, h, "mac1", "browser:webbridge:work", lease.StateDraining)
	return agent, leaseID, node
}

func TestReclaimFlightSeparatesResourceLeaseCompanionAndPrevious(t *testing.T) {
	h := startGateway(t)
	g := h.g
	const device = "mac1"
	g.mu.Lock()
	g.registerReclaimInFlightLocked(device, "same", "rcl_a", []string{"exec", lease.ResourceFS})
	g.registerReclaimInFlightLocked(device, "lease-b", "rcl_b", []string{"same", lease.ResourceFS})
	g.mu.Unlock()

	// BUSY is the wire path that associates the old reply with the new command.
	g.applyReclaimResult(proto.WSMessage{Device: device, LeaseID: "same", ReclaimID: "rcl_a", PreviousReclaimID: "same", ErrorCode: proto.BUSY})
	g.mu.Lock()
	defer g.mu.Unlock()
	flight := g.reclaimInFlight[device]
	if flight.leases["same"] != "rcl_a" || flight.resources["same"] != "rcl_b" || flight.previous["same"] != "rcl_a" {
		t.Fatalf("resource, lease and previous IDs must not overwrite one another: %+v", flight)
	}
	current := func(id string, resources ...string) bool {
		return g.reclaimResultCurrentLocked(proto.WSMessage{Device: device, ReclaimID: id, Resources: resources})
	}
	if !current("rcl_a", "exec", lease.ResourceFS) || !current("rcl_b", "same", lease.ResourceFS) || current("rcl_b", "exec") {
		t.Fatal("shared companion matches independent commands, while exclusive resources must match their own command")
	}
	g.unregisterReclaimInFlightByIDLocked(device, "rcl_a")
	flight = g.reclaimInFlight[device]
	if current("rcl_a") || current("rcl_a", lease.ResourceFS) || !current("rcl_b", "same", lease.ResourceFS) ||
		flight.leases["same"] != "" || flight.previous["same"] != "" || flight.resources["same"] != "rcl_b" {
		t.Fatalf("retiring one command removed the wrong identities: %+v", flight)
	}
	g.unregisterReclaimInFlightByIDLocked(device, "rcl_b")
	g.registerReclaimInFlightLocked(device, "", "rcl_companion", []string{lease.ResourceFS})
	if !current("rcl_companion") || !current("rcl_companion", lease.ResourceFS) {
		t.Fatal("a companion-only command must match full and partial results")
	}
	g.unregisterReclaimInFlightByIDLocked(device, "rcl_companion")
	if _, ok := g.reclaimInFlight[device]; ok {
		t.Fatal("last result left command state for device")
	}
}

func assertResourceState(t *testing.T, h *harness, device, resource, want string) {
	t.Helper()
	var state string
	err := h.g.db.QueryRow(`SELECT state FROM (`+projectedResourceStates+`) WHERE device = ? AND resource = ?`, device, resource).Scan(&state)
	if err != nil {
		t.Fatalf("resource %s/%s state lookup: %v", device, resource, err)
	}
	if state != want {
		t.Fatalf("resource %s/%s state=%q want %q", device, resource, state, want)
	}
}

// sentinelDrainingResource 插入一个不相关 draining 浏览器资源作哨兵：设备状态
// 上报触发的重验帧必须恰好只含哨兵、不含在飞资源，正向断言替代负读（负读
// 超时会关闭 coder/websocket 连接，后续无法继续用同一条连接）。
func sentinelDrainingResource(t *testing.T, h *harness, resource string) {
	t.Helper()
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', ?, 'draining', 0)`, resource); err != nil {
		t.Fatal(err)
	}
}

// assertRevalidateSkipsInFlight 断言重验帧恰好只含哨兵资源。
func assertRevalidateSkipsInFlight(t *testing.T, node *fakeNodeConn, sentinel string) {
	t.Helper()
	clear := node.readFrame(t, "revalidate dispatch after status report")
	if clear.Type != proto.WSReclaimClear || clear.Op != proto.ReclaimRevalidate ||
		!slices.Equal(clear.Resources, []string{sentinel}) {
		t.Fatalf("revalidate dispatch=%+v want reclaim_clear revalidate [%s] only (in-flight resource must be skipped)", clear, sentinel)
	}
}

// 回收未收敛时，重验不得覆盖在飞资源。已经落库并授予下一个持有者后，
// 即使旧回收触发的 grant 通知仍阻塞，新持有者的归还也必须下发自己的回收。
func TestReclaimHandoffAllowsNextReleaseWhileGrantNotificationBlocks(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	if err := h.g.setDeviceStatus("mac1", proto.DeviceOnline, "1", "boot_r26"); err != nil {
		t.Fatal(err)
	}
	_, leaseID, node := setupReleaseInFlight(t, h, token)
	sentinel := "browser:webbridge:work2"
	sentinelDrainingResource(t, h, sentinel)
	if err := reportDeviceStatus(h.g, "mac1", proto.DeviceOnline, "probe"); err != nil {
		t.Fatal(err)
	}
	assertRevalidateSkipsInFlight(t, node, sentinel)
	waiter := h.createAgent(t, "mac1:browser:webbridge:work")
	id, err := h.g.lookupToken(waiter)
	if err != nil {
		t.Fatal(err)
	}
	secret := "successor-test-secret"
	entry := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: id.tokenID, wants: []string{"browser:webbridge:work"}, ttl: time.Minute,
		ch: make(chan queueResult, 1), holderKeyHash: hashToken(secret)}
	block := make(chan struct{})
	blocking := &wsSession{device: "mac1", blockWrite: block, writeEntered: make(chan struct{}, 8)}
	h.g.mu.Lock()
	live := h.g.conns["mac1"]
	h.g.conns["mac1"] = blocking
	h.g.enqueueLocked(entry)
	h.g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.g.applyReclaimResult(proto.WSMessage{
			Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
			Device: "mac1", Resources: []string{"browser:webbridge:work"}, Status: proto.ReclaimOK,
			ReclaimID: node.reclaimID, ResourceVerdicts: readyVerdicts(1, "browser:webbridge:work"),
		})
	}()
	defer func() {
		h.g.mu.Lock()
		h.g.conns["mac1"] = live
		h.g.mu.Unlock()
		close(block)
		<-done
	}()
	select {
	case <-blocking.writeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("result processing did not reach the lease push")
	}
	// 只把后续写导回真实 WebSocket，不经 hello，也不清登记；旧通知仍暂停。
	h.g.mu.Lock()
	h.g.conns["mac1"] = live
	h.g.mu.Unlock()
	var successor string
	select {
	case result := <-entry.ch:
		if result.err != nil || result.l == nil {
			t.Fatalf("queued acquisition did not succeed: %+v", result)
		}
		successor = result.l.ID
	default:
		t.Fatal("grant notification started before granting the queued lease")
	}
	h.do(t, waiter, "POST", "/v1/leases/release", map[string]string{"lease_id": successor + "." + secret}, http.StatusOK)
	if update := node.readFrame(t, "successor release"); update.Type != proto.WSLeaseUpdate || update.Op != "release" {
		t.Fatalf("successor lease update: %+v", update)
	}
	next := node.readFrame(t, "successor reclaim while the earlier grant write remains blocked")
	if next.Type != proto.WSReclaim || next.LeaseID != successor || next.ReclaimID == "" || next.ReclaimID == node.reclaimID ||
		!slices.Equal(next.LeaseResources, []string{"browser:webbridge:work"}) {
		t.Fatalf("successor reclaim: %+v", next)
	}
}

// 回收回 draining 与状态上报先后到达，两种顺序下都恰好下发一条 reclaim_clear：
// 上报先到时会被仍在飞的回收挡住；回收结果注销后触发重验。
func TestReclaimDrainingResultRecoversRegardlessOfReportOrder(t *testing.T) {
	t.Parallel()
	drainingResult := func(leaseID, reclaimID string) proto.WSMessage {
		return proto.WSMessage{
			Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
			Device: "mac1", Resources: []string{"browser:webbridge:work"},
			Status: proto.ReclaimDraining, Error: "health check: locked",
			ReclaimID: reclaimID, ResourceVerdicts: readyVerdicts(1, "browser:webbridge:work"),
		}
	}
	t.Run("result finishes, later report must not double dispatch", func(t *testing.T) {
		h := startGateway(t)
		_, leaseID, node := setupReleaseInFlight(t, h, h.addDevice(t, "mac1"))
		node.send(t, drainingResult(leaseID, node.reclaimID))
		// defer 补发的 reclaim_clear 即处理完成同步点（设备 online，无需再等上报）。
		clear := node.readFrame(t, "revalidate dispatched on draining result")
		if clear.Type != proto.WSReclaimClear || clear.Op != proto.ReclaimRevalidate ||
			!slices.Equal(clear.Resources, []string{"browser:webbridge:work"}) {
			t.Fatalf("dispatch=%+v want reclaim_clear revalidate [browser:webbridge:work]", clear)
		}
		node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
		node.sendStatusBarrier(t, h, "mac1")
		node.expectSilence(t, "second report must not redispatch (already in flight)")
	})
	t.Run("report arrives before result processing finishes", func(t *testing.T) {
		h := startGateway(t)
		_, leaseID, node := setupReleaseInFlight(t, h, h.addDevice(t, "mac1"))
		node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
		node.send(t, drainingResult(leaseID, node.reclaimID))
		clear := node.readFrame(t, "revalidate dispatched after result processing")
		if clear.Type != proto.WSReclaimClear || clear.Op != proto.ReclaimRevalidate ||
			!slices.Equal(clear.Resources, []string{"browser:webbridge:work"}) {
			t.Fatalf("dispatch=%+v want reclaim_clear revalidate [browser:webbridge:work]", clear)
		}
		node.expectSilence(t, "exactly one revalidate dispatch")
	})
}

// revalidate/clear 结果回 draining 时不得自动补发重验：节点对设备级失败
// 持续回 draining，自动补发会形成重验循环；等下一次设备状态上报触发。
func TestRevalidateDrainingResultDoesNotLoop(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	_, _, node := advanceToRevalidateInFlight(t, h, h.addDevice(t, "mac1"))
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRevalidate, Device: "mac1",
		Resources: []string{"browser:webbridge:work"}, Status: proto.ReclaimDraining, Error: "health check: locked",
		ReclaimID: node.reclaimID, ResourceVerdicts: readyVerdicts(2, "browser:webbridge:work"),
	})
	// 负读在前：设备 online 时 revalidate 结果回 draining 不得自动补发，
	// 若被注入成补发，帧会在处理 goroutine 完成后立刻到达；正读在后，
	// 登记解除（或注入版再登记卡住）作为处理完成的第二证据。
	node.expectSilenceFor(t, 2*time.Second, "revalidate draining result must not auto-redspatch while device online")
	waitFor(t, "revalidate draining result processed", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		_, busy := h.g.reclaimInFlight["mac1"].resources["browser:webbridge:work"]
		return !busy
	})
	node.expectSilence(t, "revalidate draining result must not auto-redspatch while device online")
	assertResourceState(t, h, "mac1", "browser:webbridge:work", lease.StateDraining)
}

// 回收或重验已下发、未收到终态期间，设备状态上报与管理员 clear 不得把资源
// 当成设备故障停住的 draining 放回：真机互斥被打破（归还后立即重新申请的
// 新实例被仍在跑的旧回收杀掉）正是这个缺口。
func TestReclaimInFlightBlocksPrematureRelease(t *testing.T) {
	t.Parallel()
	t.Run("status reports skip in-flight reclaim", func(t *testing.T) { // (a)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, node := setupReleaseInFlight(t, h, token)
		for i, sentinel := range []string{"browser:webbridge:work2", "browser:webbridge:work3"} {
			sentinelDrainingResource(t, h, sentinel)
			node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline,
				ResourceReadiness: []proto.ResourceReadiness{{Resource: lease.ResourceDesktop, Ready: i > 0, Seq: int64(i + 1)}}})
			node.sendStatusBarrier(t, h, "mac1")
			assertRevalidateSkipsInFlight(t, node, sentinel)
		}
		assertResourceState(t, h, "mac1", "browser:webbridge:work", lease.StateDraining)
	})

	t.Run("ok result restores availability", func(t *testing.T) { // (b)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		agent, leaseID, node := setupReleaseInFlight(t, h, token)
		// 资源级回执回显下发范围。
		node.send(t, proto.WSMessage{
			Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
			Device: "mac1", Status: proto.ReclaimOK, ReclaimID: node.reclaimID,
			Resources: []string{"browser:webbridge:work"}, ResourceVerdicts: readyVerdicts(1, "browser:webbridge:work"),
		})
		waitResourceClean(t, h, "mac1", "browser:webbridge:work")
		leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
			"device": "mac1", "resource": "browser:webbridge:work", "ttl_seconds": 300,
		}, http.StatusOK))
	})

	t.Run("draining result revalidates on recover", func(t *testing.T) { // (c)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, node := advanceToRevalidateInFlight(t, h, token)
		node.expectSilence(t, "exactly one revalidate dispatch")
		assertResourceState(t, h, "mac1", "browser:webbridge:work", lease.StateDraining)
	})

	t.Run("revalidate in flight dispatches once", func(t *testing.T) { // (d)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, node := advanceToRevalidateInFlight(t, h, token)
		for i, sentinel := range []string{"browser:webbridge:work2", "browser:webbridge:work3"} {
			sentinelDrainingResource(t, h, sentinel)
			node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline,
				ResourceReadiness: []proto.ResourceReadiness{{Resource: lease.ResourceDesktop, Ready: i > 0, Seq: int64(i + 1)}}})
			node.sendStatusBarrier(t, h, "mac1")
			assertRevalidateSkipsInFlight(t, node, sentinel)
		}
		assertResourceState(t, h, "mac1", "browser:webbridge:work", lease.StateDraining)
	})

	t.Run("reconnect clears registry and revalidates", func(t *testing.T) { // (e)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, node := advanceToRevalidateInFlight(t, h, token)
		_ = node.conn.Close(websocket.StatusGoingAway, "test")
		waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
		node2 := dialFakeNode(t, h, "mac1", token, map[string]string{"browser:webbridge:work": "webbridge"})
		node2.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
		var clear proto.WSMessage
		for {
			clear = node2.readFrame(t, "after reconnect")
			if clear.Type == proto.WSLeaseUpdate {
				continue // hello 时推送的活跃租约 grant
			}
			break
		}
		if clear.Type != proto.WSReclaimClear || clear.Op != proto.ReclaimRevalidate ||
			!slices.Equal(clear.Resources, []string{"browser:webbridge:work"}) {
			t.Fatalf("after reconnect dispatch=%+v want reclaim_clear revalidate [browser:webbridge:work]", clear)
		}
	})

	t.Run("device clear skips reclaim in progress", func(t *testing.T) { // (f)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, _ = setupReleaseInFlight(t, h, token)
		raw := h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
		var out struct {
			Skipped []map[string]any `json:"skipped"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range out.Skipped {
			if s["device"] != "mac1" || s["reason"] != "reclaim in progress" {
				continue
			}
			res, ok := s["resources"].([]any)
			if !ok || len(res) != 1 || res[0] != "browser:webbridge:work" {
				t.Fatalf("skipped entry resources=%v want [browser:webbridge:work]", s["resources"])
			}
			found = true
		}
		if !found {
			t.Fatalf("device clear skipped=%v want reclaim-in-progress entry for browser:webbridge:work", out.Skipped)
		}
	})
}

func seedReclaimID(t *testing.T, h *harness, device, reclaimID string, resources ...string) {
	t.Helper()
	h.g.registerReclaimInFlight(device, reclaimID, resources)
}

func reconnectPendingReclaim(t *testing.T, h *harness, token string, node *fakeNodeConn) (*fakeNodeConn, proto.WSMessage) {
	t.Helper()
	_ = node.conn.Close(websocket.StatusGoingAway, "test")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	node2 := dialFakeNode(t, h, "mac1", token, map[string]string{"browser:webbridge:work": "webbridge"})
	node2.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
	var b proto.WSMessage
	for {
		b = node2.readFrame(t, "after reconnect")
		if b.Type == proto.WSLeaseUpdate {
			continue
		}
		break
	}
	if b.Type != proto.WSReclaim || b.Reason != proto.ReclaimRelease ||
		!slices.Equal(b.Resources, []string{"browser:webbridge:work"}) {
		t.Fatalf("after reconnect dispatch=%+v want pending reclaim release [browser:webbridge:work]", b)
	}
	return node2, b
}

// 旧回执 A 已读未应用 → 换连接下发 B → 再应用 A：成功/失败/clear 都不得改写 B。
func TestStaleReclaimResultDoesNotRewriteNewRound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, op, status string }{
		{"old success", proto.ReclaimRelease, proto.ReclaimOK},
		{"old failure", proto.ReclaimRelease, proto.ReclaimQuarantine},
		{"old clear", "clear", proto.ReclaimOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			token := h.addDevice(t, "mac1")
			_, leaseID, node := setupReleaseInFlight(t, h, token)
			node2, b := reconnectPendingReclaim(t, h, token, node)
			h.g.applyReclaimResult(proto.WSMessage{
				Type: proto.WSReclaimResult, Op: tc.op, LeaseID: leaseRawID(leaseID), Device: "mac1",
				Resources: []string{"browser:webbridge:work"}, Status: tc.status, ReclaimID: node.reclaimID, ResourceVerdicts: readyVerdicts(1, "browser:webbridge:work"),
			})
			assertResourceState(t, h, "mac1", "browser:webbridge:work", lease.StateDraining)
			h.g.mu.Lock()
			got := h.g.reclaimInFlight["mac1"].resources["browser:webbridge:work"]
			h.g.mu.Unlock()
			if got != b.ReclaimID {
				t.Fatalf("inflight reclaim_id=%q want new round %q", got, b.ReclaimID)
			}
			node2.send(t, proto.WSMessage{
				Type: proto.WSReclaimResult, Op: b.Reason, Device: "mac1", LeaseID: b.LeaseID,
				Resources: b.Resources, Status: proto.ReclaimOK, ReclaimID: b.ReclaimID, ResourceVerdicts: readyVerdicts(2, b.Resources...),
			})
			waitResourceClean(t, h, "mac1", "browser:webbridge:work")
		})
	}
}
