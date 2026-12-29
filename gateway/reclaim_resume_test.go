package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// framePump 常驻读泵：后台 goroutine 持续 Read（coder/websocket 的 Read ctx
// 超时会关闭整个连接，带超时的直读负读会废掉连接），帧进 channel 供测试带
// 超时取用，负读超时后连接仍可继续使用。本文件三个测试共用。
type framePump struct {
	frames chan proto.WSMessage
}

func startFramePump(t *testing.T, node *fakeNodeConn) *framePump {
	t.Helper()
	p := &framePump{frames: make(chan proto.WSMessage, 16)}
	go func() {
		for {
			_, payload, err := node.conn.Read(context.Background())
			if err != nil {
				close(p.frames)
				return
			}
			var msg proto.WSMessage
			if json.Unmarshal(payload, &msg) != nil {
				close(p.frames)
				return
			}
			node.recordCommand(msg)
			p.frames <- msg
		}
	}()
	// cleanup 先关连接让 pump 的 Read 返回错误退出、channel 关闭，drain 才能结束；
	// t.Cleanup 是 LIFO，本 cleanup 先于 dialFakeNode 的 conn.Close 执行。
	t.Cleanup(func() {
		_ = node.conn.Close(websocket.StatusNormalClosure, "test done")
		for range p.frames {
		}
	})
	return p
}

func (p *framePump) readFrame(t *testing.T, desc string) proto.WSMessage {
	t.Helper()
	select {
	case msg, ok := <-p.frames:
		if !ok {
			t.Fatalf("%s: connection closed before any frame", desc)
		}
		return msg
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: no frame within 5s", desc)
		return proto.WSMessage{}
	}
}

// expectNone 断言窗口内无帧：读到帧或连接关闭都算失败；超时后连接仍可用。
func (p *framePump) expectNone(t *testing.T, window time.Duration, desc string) {
	t.Helper()
	select {
	case msg, ok := <-p.frames:
		if ok {
			t.Fatalf("%s: want no frame, got %+v", desc, msg)
		}
		t.Fatalf("%s: connection closed while expecting silence", desc)
	case <-time.After(window):
	}
}

// issue #80：锁屏期间整租约归还只标待回收（releaseAllowed=false，reason=
// release_offline），节点连接未断时解锁恢复 online 不产生 hello，待回收无人
// 推进，资源被旧租约占住直到碰巧重连。设备恢复到资源可用时必须推进待回收。
func TestLockedReleaseResumesReclaimOnOnlineWithoutReconnect(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	p := startFramePump(t, node)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))
	grant := p.readFrame(t, "acquire grant")
	if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" {
		t.Fatalf("frame=%+v want grant lease_update", grant)
	}

	// 锁屏上报（连接保持）→ 整租约归还走待回收分支。
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "screen locked"})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceLocked)
	raw := h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	if !bytes.Contains(raw, []byte(`"reclaim_pending":true`)) || !bytes.Contains(raw, []byte(lease.ReclaimOffline)) {
		t.Fatalf("locked release want pending reclaim, got %s", raw)
	}
	relUpd := p.readFrame(t, "release lease_update")
	if relUpd.Type != proto.WSLeaseUpdate || relUpd.Op != "release" {
		t.Fatalf("frame=%+v want release lease_update, got %+v", relUpd, relUpd)
	}

	// 解锁恢复 online（ws 不断开）：待回收自动推进，下发回收帧。
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, Reason: "unlocked"})
	frame := p.readFrame(t, "resume reclaim after online without reconnect")
	if frame.Type != proto.WSReclaim || frame.LeaseID != leaseRawID(l) || frame.ReclaimID == "" ||
		frame.Reason != lease.ReclaimOffline || len(frame.Resources) != 0 ||
		!slices.Equal(frame.LeaseResources, []string{"echo"}) {
		t.Fatalf("resume frame=%+v want reclaim lease_id=%s reason=%s lease_resources=[echo]", frame, leaseRawID(l), lease.ReclaimOffline)
	}

	// 节点完成回收序列，按真实回执形状回报（Op 回显回收 Reason，ReclaimID 原样）。
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: lease.ReclaimOffline, LeaseID: leaseRawID(l), Device: "mac1",
		Status: proto.ReclaimOK, ReclaimID: frame.ReclaimID,
	})

	// 资源放回可用：新持有者拿到新租约。
	b := h.createAgent(t, "mac1:echo")
	waitFor(t, "resource acquirable after resumed reclaim", func() bool {
		out := postAcquire(t, h.url, b, map[string]any{"device": "mac1", "resource": "echo"})
		var parsed struct {
			LeaseID string `json:"lease"`
		}
		return json.Unmarshal(out, &parsed) == nil && parsed.LeaseID != "" && parsed.LeaseID != l
	})
}

// 推进的回收健康检查失败回 draining：待回收标记清掉、资源保持 draining，
// 设备仍 online 时立即补一次重验（reclaim_clear）；此后重验失败不再自动
// 重发，等下一次状态恢复——且不再出现第二条 reclaim 帧。
func TestResumedReclaimDrainingRevalidatesWithoutSecondReclaim(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	p := startFramePump(t, node)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))
	if f := p.readFrame(t, "acquire grant"); f.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", f)
	}
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "screen locked"})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceLocked)
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	if f := p.readFrame(t, "release lease_update"); f.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", f)
	}

	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, Reason: "unlocked"})
	frame := p.readFrame(t, "resume reclaim after online")
	if frame.Type != proto.WSReclaim || frame.ReclaimID == "" {
		t.Fatalf("frame=%+v want reclaim with reclaim_id", frame)
	}
	// 回收健康检查失败（设备级 draining）：回执带 Status 与 Error，无 FailedResources。
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: lease.ReclaimOffline, LeaseID: leaseRawID(l), Device: "mac1",
		Status: proto.ReclaimDraining, Error: "health check: upstream unreachable", ReclaimID: frame.ReclaimID,
	})
	// 设备仍 online，draining 结果处理完立即补重验：reclaim_clear（op=revalidate）。
	rev := p.readFrame(t, "revalidate clear after draining result")
	if rev.Type != proto.WSReclaimClear || rev.Op != proto.ReclaimRevalidate ||
		!slices.Equal(rev.Resources, []string{"echo"}) || rev.ReclaimID == "" {
		t.Fatalf("frame=%+v want reclaim_clear revalidate [echo]", rev)
	}
	// 重验也失败：保持 draining，不自动重发（revalidate 结果不触发再次重验）。
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRevalidate, LeaseID: leaseRawID(l), Device: "mac1",
		Resources: []string{"echo"}, Status: proto.ReclaimDraining,
		Error: "health check: still failing", ReclaimID: rev.ReclaimID,
	})
	p.expectNone(t, 300*time.Millisecond, "revalidate draining must not re-dispatch automatically")

	// 下一次状态恢复只走重验通道：reclaim_clear，绝无第二条 reclaim。
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, Reason: "probe again"})
	rev2 := p.readFrame(t, "revalidate clear on next online")
	if rev2.Type != proto.WSReclaimClear || rev2.Op != proto.ReclaimRevalidate {
		t.Fatalf("frame=%+v want reclaim_clear revalidate on recovery, got a second reclaim?", rev2)
	}
	p.expectNone(t, 300*time.Millisecond, "no further frames after single revalidate")
}

// 基线锁定：节点真正离线（无 ws 会话）期间归还的待回收租约，不在归还时下发，
// 由重连 hello 补发——重构后 hello 补发行为保持不变。
func TestOfflineReleaseReclaimStillResumesOnHello(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 300}, http.StatusOK))
	if f := node.readFrame(t, "acquire grant"); f.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", f)
	}

	// 节点进程消失（关连接触发 dropConn→offline），归还只标待回收。
	_ = node.conn.Close(websocket.StatusGoingAway, "node gone")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	raw := h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	if !bytes.Contains(raw, []byte(`"reclaim_pending":true`)) {
		t.Fatalf("offline release want pending reclaim, got %s", raw)
	}

	// 重连 hello（同 boot）：补发待回收。
	node2 := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	frame := node2.readFrame(t, "hello resumed reclaim")
	if frame.Type != proto.WSReclaim || frame.LeaseID != leaseRawID(l) || frame.ReclaimID == "" ||
		frame.Reason != lease.ReclaimOffline {
		t.Fatalf("hello frame=%+v want reclaim for %s reason=%s", frame, l, lease.ReclaimOffline)
	}
	node2.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: lease.ReclaimOffline, LeaseID: leaseRawID(l), Device: "mac1",
		Status: proto.ReclaimOK, ReclaimID: frame.ReclaimID,
	})
	b := h.createAgent(t, "mac1:echo")
	waitFor(t, "resource acquirable after hello resumed reclaim", func() bool {
		out := postAcquire(t, h.url, b, map[string]any{"device": "mac1", "resource": "echo"})
		var parsed struct {
			LeaseID string `json:"lease"`
		}
		return json.Unmarshal(out, &parsed) == nil && parsed.LeaseID != "" && parsed.LeaseID != l
	})
}
