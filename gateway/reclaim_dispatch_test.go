package gateway

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// dispatchFailTrigger 建一个只拦指定资源 draining 写入的 SQLite 触发器：
// prepareReclaimLocked 的 setResourceState 对该资源立即 RAISE(ABORT)，
// 模拟回收派发的单点写失败（RAISE 不受 busy_timeout 影响，立即报错）。
// 触发器 WHEN 子句不接受绑定参数，资源名内联（调用方传测试内固定字面量）。
func dispatchFailTrigger(t *testing.T, h *harness, resource string) {
	t.Helper()
	if strings.ContainsAny(resource, "';\"\x00") {
		t.Fatalf("resource %q not safe to inline", resource)
	}
	if _, err := h.g.db.Exec(`CREATE TRIGGER dispatch_fail_l1 BEFORE INSERT ON resource_states
		WHEN NEW.resource = '` + resource + `'
		BEGIN SELECT RAISE(ABORT, 'injected dispatch failure'); END;`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := h.g.db.Exec(`DROP TRIGGER IF EXISTS dispatch_fail_l1`); err != nil {
			t.Fatal(err)
		}
	})
}

func dropDispatchFailTrigger(t *testing.T, h *harness) {
	t.Helper()
	if _, err := h.g.db.Exec(`DROP TRIGGER dispatch_fail_l1`); err != nil {
		t.Fatal(err)
	}
}

func assertLeasePending(t *testing.T, h *harness, handle string, want bool) {
	t.Helper()
	var pending int
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at IS NOT NULL FROM leases WHERE id = ?`, leaseRawID(handle)).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if (pending == 1) != want {
		t.Fatalf("lease %s reclaim_pending=%d want %v", leaseRawID(handle), pending, want)
	}
}

// #449 A3：租约刚过期、5s 清扫拍前收到 renew/extend——只拒绝（LEASE_EXPIRED），
// 不做「只写 reclaim_pending_at 不派发」的半套迁移；随后清扫转态并派发，
// 资源不永久占用。改坏 routes_lease.go 的 renew/extend 过期分支或清扫转态会红。
func TestExpiredRenewRejectedThenSweepDispatchesReclaim(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))
	if f := node.readFrame(t, "acquire grant"); f.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", f)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`, h.g.clock.Now().Unix()-10, leaseRawID(l)); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": l}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.LEASE_EXPIRED {
		t.Fatalf("expired renew want LEASE_EXPIRED got %s (%s)", code, raw)
	}
	raw = h.do(t, a, "POST", "/v1/leases/extend", map[string]any{"lease_id": l, "ttl_seconds": 100}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.LEASE_EXPIRED {
		t.Fatalf("expired extend want LEASE_EXPIRED got %s (%s)", code, raw)
	}
	// 半套迁移已根除：拒绝不落 reclaim_pending_at，转态统一归清扫。
	assertLeasePending(t, h, l, false)
	h.g.sweepExpiredNow()
	assertLeasePending(t, h, l, true)
	// 清扫必派发：release 通知与回收指令先后到达节点。
	if rel := node.readFrame(t, "sweep release notice"); rel.Type != proto.WSLeaseUpdate || rel.Op != "release" {
		t.Fatalf("frame=%+v want release lease_update", rel)
	}
	rec := node.readFrame(t, "sweep reclaim dispatch")
	if rec.Type != proto.WSReclaim || rec.LeaseID != leaseRawID(l) || rec.ReclaimID == "" ||
		rec.Reason != proto.ReclaimExpired || !slices.Equal(rec.LeaseResources, []string{"echo"}) {
		t.Fatalf("frame=%+v want expired reclaim [echo] for %s", rec, leaseRawID(l))
	}
	// 回收完成资源放回：资源不永久占用。
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimExpired, LeaseID: leaseRawID(l), Device: "mac1",
		Status: proto.ReclaimOK, ReclaimID: rec.ReclaimID,
	})
	waitResourceClean(t, h, "mac1", "echo")
	b := h.createAgent(t, "mac1:echo")
	acquireBody(t, h, b, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK)
}

// #449 A8：release 时回收派发首次失败（注入 draining 写失败），持有者重试
// 只会命中幂等分支不再派发；清扫对账必须把已提交的待回收意图补发出去。
// 改坏 reconcilePendingReclaims 或 sweepExpiredNow 的接线会红。
func TestReleaseDispatchFailureRecoveredBySweepReconcile(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))
	if f := node.readFrame(t, "acquire grant"); f.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", f)
	}
	dispatchFailTrigger(t, h, "echo")
	// 归还落库成功、派发失败：请求 500，回收意图已持久化。
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusInternalServerError)
	if rel := node.readFrame(t, "release notice"); rel.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", rel)
	}
	assertLeasePending(t, h, l, true)
	// 注入解除后，对账入口补发回收（失败路径已注销在飞登记）。
	dropDispatchFailTrigger(t, h)
	h.g.reconcilePendingReclaims()
	rec := node.readFrame(t, "reconciled reclaim")
	if rec.Type != proto.WSReclaim || rec.LeaseID != leaseRawID(l) || rec.ReclaimID == "" ||
		rec.Reason != proto.ReclaimRelease || !slices.Equal(rec.LeaseResources, []string{"echo"}) {
		t.Fatalf("frame=%+v want release reclaim [echo] for %s", rec, leaseRawID(l))
	}
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(l), Device: "mac1",
		Status: proto.ReclaimOK, ReclaimID: rec.ReclaimID,
	})
	waitResourceClean(t, h, "mac1", "echo")
}

// #449 A8：resumePendingReclaims 首条派发失败不得中断整批（l1 失败后 l2
// 仍被派发）；被跳过的租约由清扫对账补发。改坏 resume 的 continue 或
// reconcile 的遍历会红。
func TestResumeReclaimContinuesAfterSingleDispatchFailure(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{
		"browser:webbridge:work": "webbridge", "browser:webbridge:personal": "webbridge",
	})
	a := h.createAgent(t, "mac1:browser:webbridge:work")
	b := h.createAgent(t, "mac1:browser:webbridge:personal")
	l1 := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "browser:webbridge:work", "ttl_seconds": 300}, http.StatusOK))
	l2 := leaseIDFrom(t, acquireBody(t, h, b, map[string]any{"device": "mac1", "resource": "browser:webbridge:personal", "ttl_seconds": 300}, http.StatusOK))
	for _, desc := range []string{"l1 grant", "l2 grant"} {
		if f := node.readFrame(t, desc); f.Type != proto.WSLeaseUpdate {
			t.Fatalf("%s: frame=%+v want lease_update", desc, f)
		}
	}
	dispatchFailTrigger(t, h, "browser:webbridge:work")
	// 首条（work）归还落库成功、派发失败。
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l1}, http.StatusInternalServerError)
	if rel := node.readFrame(t, "l1 release notice"); rel.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", rel)
	}
	assertLeasePending(t, h, l1, true)
	// 节点离线期间第二租约过期：清扫转态（无会话，不派发）。
	_ = node.conn.Close(websocket.StatusGoingAway, "node gone")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	if _, err := h.g.db.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`, h.g.clock.Now().Unix()-10, leaseRawID(l2)); err != nil {
		t.Fatal(err)
	}
	h.g.sweepExpiredNow()
	assertLeasePending(t, h, l2, true)

	// 重连 hello：resume 遍历 [l1, l2]——l1 注入失败只记日志继续，l2 照常派发。
	node2 := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{
		"browser:webbridge:work": "webbridge", "browser:webbridge:personal": "webbridge",
	})
	rec2 := node2.readFrame(t, "hello resumed l2 reclaim")
	if rec2.Type != proto.WSReclaim || rec2.LeaseID != leaseRawID(l2) || rec2.ReclaimID == "" ||
		rec2.Reason != proto.ReclaimExpired || !slices.Equal(rec2.LeaseResources, []string{"browser:webbridge:personal"}) {
		t.Fatalf("frame=%+v want expired reclaim [personal] for %s", rec2, leaseRawID(l2))
	}
	// 注入解除后清扫对账补发 l1（在飞键只挡 l2 的重复派发，不挡 l1）。
	dropDispatchFailTrigger(t, h)
	h.g.reconcilePendingReclaims()
	rec1 := node2.readFrame(t, "reconciled l1 reclaim")
	if rec1.Type != proto.WSReclaim || rec1.LeaseID != leaseRawID(l1) || rec1.ReclaimID == "" ||
		rec1.Reason != proto.ReclaimRelease || !slices.Equal(rec1.LeaseResources, []string{"browser:webbridge:work"}) {
		t.Fatalf("frame=%+v want release reclaim [work] for %s", rec1, leaseRawID(l1))
	}
	for _, rec := range []proto.WSMessage{rec2, rec1} {
		node2.send(t, proto.WSMessage{
			Type: proto.WSReclaimResult, Op: rec.Reason, LeaseID: rec.LeaseID, Device: "mac1",
			Status: proto.ReclaimOK, ReclaimID: rec.ReclaimID,
		})
	}
	waitResourceClean(t, h, "mac1", "browser:webbridge:work")
	waitResourceClean(t, h, "mac1", "browser:webbridge:personal")
}

// #449 A4：设备离线期间已有排队等待者、资源已空闲——hello 恢复 online 后
// 必须 pump 授予，不让等待者白等至 deadline 报 BUSY。回收完成时设备 locked，
// 那次 pump 空转（BUSY 留队），所以等待者的授予只能来自 hello 后的 pump。
// 改坏 ws.go hello 后的 pump 接线会红。
func TestHelloPumpsQueuedWaiter(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"desktop:agent-desktop": "desktop"})
	a := h.createAgent(t, "mac1:desktop:agent-desktop")
	b := h.createAgent(t, "mac1:desktop:agent-desktop")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "desktop:agent-desktop", "ttl_seconds": 300}, http.StatusOK))
	if f := node.readFrame(t, "acquire grant"); f.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", f)
	}
	// b 在设备 online、desktop 被占时排队。
	done := make(chan []byte, 1)
	go func() {
		done <- postAcquire(t, h.url, b, map[string]any{"device": "mac1", "resource": "desktop:agent-desktop", "wait_seconds": 20})
	}()
	waitFor(t, "b enters queue", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})
	// 锁屏关闭设备级授予窗口（b 已在队，无人 pump 踢它）。
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "screen locked"})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceLocked)
	// a 租约过期：清扫转态并在线派发；回收完成时 pump 因 locked 空转，b 留队。
	if _, err := h.g.db.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`, h.g.clock.Now().Unix()-10, leaseRawID(l)); err != nil {
		t.Fatal(err)
	}
	h.g.sweepExpiredNow()
	if rel := node.readFrame(t, "sweep release notice"); rel.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", rel)
	}
	rec := node.readFrame(t, "sweep reclaim dispatch")
	if rec.Type != proto.WSReclaim || rec.ReclaimID == "" {
		t.Fatalf("frame=%+v want reclaim", rec)
	}
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimExpired, LeaseID: leaseRawID(l), Device: "mac1",
		Status: proto.ReclaimOK, ReclaimID: rec.ReclaimID,
	})
	waitResourceClean(t, h, "mac1", "desktop:agent-desktop")
	// 资源已空闲、b 在队、设备 locked：locked 期间的回收 pump 不得授予也不得踢出。
	waitFor(t, "reclaim result processed", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		_, busy := h.g.reclaimInFlight["mac1"][leaseReclaimKey(leaseRawID(l))]
		return !busy
	})
	h.g.mu.Lock()
	queued := len(h.g.queue)
	h.g.mu.Unlock()
	if queued != 1 {
		t.Fatalf("locked reclaim completion must leave the waiter queued: queue=%d", queued)
	}
	// 节点离线：b 继续留队。
	_ = node.conn.Close(websocket.StatusGoingAway, "node gone")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	// 重连 hello：恢复 online 后 pump，b 立即获授。
	node2 := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"desktop:agent-desktop": "desktop"})
	grant := node2.readFrame(t, "hello pump grant")
	if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" {
		t.Fatalf("frame=%+v want grant lease_update", grant)
	}
	select {
	case raw := <-done:
		id := leaseIDFrom(t, raw)
		if id == "" || id == l {
			t.Fatalf("queued acquire want fresh lease, got %s", raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("hello must pump the queued waiter instead of waiting for deadline")
	}
}

// #556：禁用唯一候选立即拒绝排队者，不依赖其他推进事件。
func TestDisableRejectsQueuedWaiter(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	a := h.createAgent(t, "mac1:echo")
	b := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))
	if f := node.readFrame(t, "acquire grant"); f.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", f)
	}
	// A status round trip ensures the hello pump has finished before enqueueing.
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "locked"})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceLocked)
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	done := make(chan []byte, 1)
	go func() {
		done <- postAcquire(t, h.url, b, map[string]any{"device": "mac1", "resource": "echo", "wait_seconds": 20})
	}()
	waitFor(t, "b enters queue", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})
	h.do(t, h.admin, "POST", "/v1/admin/devices/disable", map[string]string{"name": "mac1"}, http.StatusOK)
	h.g.mu.Lock()
	queued := len(h.g.queue)
	h.g.mu.Unlock()
	if queued != 0 {
		t.Fatalf("disable must dequeue unavailable waiter, queue=%d", queued)
	}
	select {
	case raw := <-done:
		if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
			t.Fatalf("want DEVICE_UNAVAILABLE, got %s (%s)", code, raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("disable did not notify waiter")
	}
	// Disable does not remove the existing lease; renew remains unavailable until enable.
	raw := h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": l}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("disabled renew want DEVICE_UNAVAILABLE, got %s", code)
	}
	h.do(t, h.admin, "POST", "/v1/admin/devices/enable", map[string]string{"name": "mac1"}, http.StatusOK)
	h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": l}, http.StatusOK)
	if ids := activeLeaseIDs(t, h); len(ids) != 1 || ids[0] != leaseRawID(l) {
		t.Fatalf("active leases after enable=%v, want existing lease", ids)
	}
}

// #449 A4：另一候选仍被占用时等待者留队，启用空闲候选后立即授予。
func TestEnablePumpsQueuedWaiter(t *testing.T) {
	t.Parallel()
	h := twoWindowsEchoNodes(t)
	a := h.createAgent(t, "win1:echo")
	b := h.createAgent(t, "win1:echo", "win2:echo")
	other := h.createAgent(t, "win2:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "win1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))
	acquireBody(t, h, other, map[string]any{"device": "win2", "resource": "echo", "ttl_seconds": 300}, http.StatusOK)
	done := make(chan []byte, 1)
	go func() {
		done <- postAcquire(t, h.url, b, map[string]any{"platform": "windows", "resources": []string{"echo"}, "wait_seconds": 20})
	}()
	waitFor(t, "b enters queue", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		return len(h.g.queue) == 1
	})
	h.do(t, h.admin, "POST", "/v1/admin/devices/disable", map[string]string{"name": "win1"}, http.StatusOK)
	h.g.mu.Lock()
	queued := len(h.g.queue)
	h.g.mu.Unlock()
	if queued != 1 {
		t.Fatalf("busy second candidate must keep waiter queued, queue=%d", queued)
	}
	// a 归还走离线分支只标待回收。
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	assertLeasePending(t, h, l, true)
	// 模拟禁用期间占用解除且无 pump 伴随：enable pump 正是为这种窗口兜底。
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ? AND released_at IS NULL`,
		h.g.clock.Now().Unix(), leaseRawID(l)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET reclaim_pending_at = NULL, reclaim_reason = '' WHERE id = ?`, leaseRawID(l)); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, h.admin, "POST", "/v1/admin/devices/enable", map[string]string{"name": "win1"}, http.StatusOK)
	if !bytes.Contains(raw, []byte(`"status":"online"`)) {
		t.Fatalf("enable want online status, got %s", raw)
	}
	select {
	case out := <-done:
		id := leaseIDFrom(t, out)
		if id == "" || id == l {
			t.Fatalf("queued acquire want fresh lease, got %s", out)
		}
		if device := deviceFrom(t, out); device != "win1" {
			t.Fatalf("queued acquire device=%s, want win1", device)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("enable must pump the queued waiter instead of waiting for deadline")
	}
}

// 批量切换先完成所有状态写入，再重评队列；部分写入失败也要重评已写的设备。
func TestBatchDeviceTogglePumpsQueuedWaiter(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"disable", "enable", "partial failure"} {
		t.Run(scenario, func(t *testing.T) {
			h := startGateway(t)
			for _, name := range []string{"win1", "win2"} {
				tok := addDeviceTags(t, h, name, "windows", nil)
				node := dialFakeNode(t, h, name, tok, map[string]string{"echo": "echo"})
				// readLoop starts only after the hello pump has completed.
				node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "locked"})
				waitStatus(t, h, h.admin, name, proto.DeviceLocked)
				node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
				waitStatus(t, h, h.admin, name, proto.DeviceOnline)
			}
			holder := h.createAgent(t, "win1:echo", "win2:echo")
			waiter := h.createAgent(t, "win1:echo", "win2:echo")
			for _, name := range []string{"win1", "win2"} {
				acquireBody(t, h, holder, map[string]any{"device": name, "resource": "echo"}, http.StatusOK)
			}
			request := map[string]any{"platform": "windows", "resources": []string{"echo"}, "wait_seconds": 20}
			if scenario == "partial failure" {
				request = map[string]any{"device": "win1", "resource": "echo", "wait_seconds": 20}
			}
			done := make(chan []byte, 1)
			go func() { done <- postAcquire(t, h.url, waiter, request) }()
			waitFor(t, "waiter enters queue", func() bool {
				h.g.mu.Lock()
				defer h.g.mu.Unlock()
				return len(h.g.queue) == 1
			})
			// Release occupancy without a pump, as in the existing enable test.
			h.g.mu.Lock()
			if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE released_at IS NULL`, h.g.clock.Now().Unix()); err != nil {
				h.g.mu.Unlock()
				t.Fatal(err)
			}
			if scenario == "enable" {
				if _, err := h.g.db.Exec(`UPDATE devices SET disabled = 1, reported_status = status, status = ?`, proto.DeviceDisabled); err != nil {
					h.g.mu.Unlock()
					t.Fatal(err)
				}
			}
			h.g.mu.Unlock()
			if scenario == "partial failure" {
				if _, err := h.g.db.Exec(`CREATE TRIGGER fail_second_device BEFORE UPDATE ON devices WHEN OLD.name = 'win2' BEGIN SELECT RAISE(ABORT, 'injected update failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			path, status := "/v1/admin/devices/disable", http.StatusOK
			if scenario == "enable" {
				path = "/v1/admin/devices/enable"
			} else if scenario == "partial failure" {
				status = http.StatusInternalServerError
			}
			h.do(t, h.admin, "POST", path, map[string]any{"all": true}, status)
			for _, name := range []string{"win1", "win2"} {
				dev, err := h.g.getDevice(name)
				if err != nil {
					t.Fatal(err)
				}
				want := proto.DeviceDisabled
				if scenario == "enable" || (scenario == "partial failure" && name == "win2") {
					want = proto.DeviceOnline
				}
				if dev.Status != want {
					t.Fatalf("%s status=%s, want %s", name, dev.Status, want)
				}
			}
			select {
			case raw := <-done:
				if scenario == "enable" {
					if device := deviceFrom(t, raw); device != "win1" {
						t.Fatalf("batch enable granted %s, want win1", device)
					}
					leaseIDFrom(t, raw)
				} else if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
					t.Fatalf("batch disable want DEVICE_UNAVAILABLE, got %s (%s)", code, raw)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("batch toggle did not notify waiter")
			}
			var count int
			if err := h.g.db.QueryRow(`SELECT COUNT(*) FROM leases`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 2
			if scenario == "enable" {
				want = 3
			}
			if count != want {
				t.Fatalf("lease count=%d, want %d", count, want)
			}
		})
	}
}
