package gateway

import (
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// reliability-desktop-lease-dropped-on-daemon-loss（设计核对）：活跃会话
// 丢失时，设计是租约判丢失、该资源 quarantined、兄弟资源不受影响。混合租
// 约丢 browser profile：只有 browser 资源行被释放并隔离，桌面资源继续持有、
// 租约仍可用（反例 24、互斥规则）。
// 改坏 handleResourceLost 的资源释放范围（整租约判死）会红。
func TestWebBridgeDaemonLossKeepsSiblings(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	agent := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work")
	l := h.insertLeaseForToken(t, agent, "mac1", "desktop:agent-desktop", "browser:webbridge:work")

	// 守护进程丢失事件：只对 browser:webbridge:work。
	h.g.handleResourceLost("mac1", proto.WSMessage{
		Type:     proto.WSResourceLost,
		Device:   "mac1",
		LeaseID:  l.ID,
		Resource: "browser:webbridge:work",
	})

	// 租约整体未判死：桌面资源行仍持有、租约仍可用（桌面持有者不受影响）。
	l2, err := h.g.getLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if l2.ReleasedAt != nil {
		t.Fatalf("sibling lease must survive the profile loss, released_at=%v", l2.ReleasedAt)
	}
	if err := lease.CheckUsable(h.g.clock.Now().UTC(), l2); err != nil {
		t.Fatalf("desktop holder must keep a usable lease after the profile loss: %v", err)
	}
	if !heldResource(l2, "desktop:agent-desktop") {
		t.Fatal("desktop resource must stay held after the browser profile loss")
	}

	// A v6 node reports the lost resource as unclean without changing its siblings.
	seedReclaimID(t, h, "mac1", "rcl_wb", "browser:webbridge:work")
	h.g.applyReclaimResult(proto.WSMessage{
		Type:      proto.WSReclaimResult,
		Op:        proto.ReclaimResourceLost,
		LeaseID:   l.ID,
		Device:    "mac1",
		Resources: []string{"browser:webbridge:work"},
		Status:    proto.ReclaimQuarantine,
		Error:     "WebBridge daemon loss invalidated the active session",
		ReclaimID: "rcl_wb", ResourceVerdicts: []proto.ResourceVerdict{failedVerdict(1, "browser:webbridge:work", "active session lost")},
	})
	states, err := h.g.loadResourceStates()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range states {
		if s.Device != "mac1" {
			continue
		}
		if s.Resource == "browser:webbridge:work" && s.State != lease.StateQuarantined {
			t.Fatalf("lost profile resource want quarantined, got %s", s.State)
		}
		if s.Resource == "desktop:agent-desktop" && (s.State == lease.StateQuarantined || s.State == lease.StateDraining) {
			t.Fatalf("sibling desktop must be untouched, got %s", s.State)
		}
	}
	// 隔离的 browser:webbridge:work 不可申请。
	raw := acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "mac1", "resource": "browser:webbridge:work"}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("quarantined profile want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
}

// 纯 profile 租约（无桌面）：丢 work 后兄弟 profile 不受阻（不受丢损影响的
// 资源照常可申请）。
func TestWebBridgeDaemonLossSiblingProfileAcquirable(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "browser:webbridge:work", "browser:webbridge:personal")
	a := h.createAgent(t, "mac1:browser:webbridge:work", "mac1:browser:webbridge:personal")
	l := h.insertLeaseForToken(t, a, "mac1", "browser:webbridge:work")
	h.g.handleResourceLost("mac1", proto.WSMessage{
		Type: proto.WSResourceLost, Device: "mac1", LeaseID: leaseRawID(l.ID), Resource: "browser:webbridge:work",
	})
	seedReclaimID(t, h, "mac1", "rcl_wb2", "browser:webbridge:work")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimResourceLost, LeaseID: leaseRawID(l.ID),
		Device: "mac1", Resources: []string{"browser:webbridge:work"}, Status: proto.ReclaimQuarantine,
		ReclaimID: "rcl_wb2", ResourceVerdicts: []proto.ResourceVerdict{failedVerdict(1, "browser:webbridge:work", "active session lost")},
	})
	b := h.createAgent(t, "mac1:browser:webbridge:personal")
	acquireBody(t, h, b, map[string]any{"device": "mac1", "resource": "browser:webbridge:personal"}, http.StatusOK)
}

// 最后一支：browser 是租约唯一资源时，租约判丢失走非正常回收，资源隔离
// （重新探活成功不算回收完成——隔离态不会被 draining 重验清除）。
func TestWebBridgeDaemonLossLastResourceQuarantines(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:browser:webbridge:work")
	l := h.insertLeaseForToken(t, agent, "mac1", "browser:webbridge:work")

	h.g.handleResourceLost("mac1", proto.WSMessage{
		Type:     proto.WSResourceLost,
		Device:   "mac1",
		LeaseID:  l.ID,
		Resource: "browser:webbridge:work",
	})
	l2, err := h.g.getLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if l2.ReleasedAt == nil || l2.ReclaimPendingAt == nil || l2.ReclaimReason != proto.ReclaimResourceLost {
		t.Fatalf("sole-resource lease must be judged lost with reason %s, released=%v pending=%v reason=%s",
			proto.ReclaimResourceLost, l2.ReleasedAt, l2.ReclaimPendingAt, l2.ReclaimReason)
	}
	seedReclaimID(t, h, "mac1", "rcl_wb3", "browser:webbridge:work")
	h.g.applyReclaimResult(proto.WSMessage{
		Type:      proto.WSReclaimResult,
		Op:        proto.ReclaimResourceLost,
		LeaseID:   l.ID,
		Device:    "mac1",
		Resources: nil,
		Status:    proto.ReclaimQuarantine,
		ReclaimID: "rcl_wb3", ResourceVerdicts: []proto.ResourceVerdict{failedVerdict(1, "browser:webbridge:work", "active session lost")},
	})
	// 重新探活成功（设备 online）不清隔离：只有 admin clear 能恢复。
	setOnline(t, h, "mac1")
	states, err := h.g.loadResourceStates()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range states {
		if s.Device == "mac1" && s.Resource == "browser:webbridge:work" && s.State != lease.StateQuarantined {
			t.Fatalf("re-probe success must not clear the quarantine, got %s", s.State)
		}
	}
}

// 活跃会话丢失不再限浏览器：移动端 ios-sim 独占租约上报 WSResourceLost，
// 租约判死（reason=resource_lost）、资源隔离、重新申请被拒。
// 改坏 handleResourceLost 的非浏览器放行（限 IsBrowser）或通用原因写入会红。
func TestResourceLostMobileResourceQuarantines(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "ios1")
	setOnline(t, h, "ios1")
	agent := h.createAgent(t, "ios1:ios-sim")
	l := h.insertLeaseForToken(t, agent, "ios1", "ios-sim")

	h.g.handleResourceLost("ios1", proto.WSMessage{
		Type:     proto.WSResourceLost,
		Device:   "ios1",
		LeaseID:  l.ID,
		Resource: "ios-sim",
	})
	l2, err := h.g.getLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if l2.ReleasedAt == nil || l2.ReclaimPendingAt == nil || l2.ReclaimReason != proto.ReclaimResourceLost {
		t.Fatalf("mobile resource loss must judge the lease lost with reason %s, released=%v pending=%v reason=%s",
			proto.ReclaimResourceLost, l2.ReleasedAt, l2.ReclaimPendingAt, l2.ReclaimReason)
	}
	seedReclaimID(t, h, "ios1", "rcl_mob", "ios-sim")
	h.g.applyReclaimResult(proto.WSMessage{
		Type:      proto.WSReclaimResult,
		Op:        proto.ReclaimResourceLost,
		LeaseID:   l.ID,
		Device:    "ios1",
		Resources: nil,
		Status:    proto.ReclaimQuarantine,
		ReclaimID: "rcl_mob", ResourceVerdicts: []proto.ResourceVerdict{failedVerdict(1, "ios-sim", "active session lost")},
	})
	states, err := h.g.loadResourceStates()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range states {
		if s.Device == "ios1" && s.Resource == "ios-sim" && s.State != lease.StateQuarantined {
			t.Fatalf("lost mobile resource want quarantined, got %s", s.State)
		}
	}
	raw := acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "ios1", "resource": "ios-sim"}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("quarantined mobile resource want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
}

// 非法上报（资源未被该租约持有 / 空 Resource）被忽略：租约不受影响。
// 红验不适用：锁定的是拒绝路径不变式，旧（IsBrowser 拒绝）与新（空校验 +
// heldResource 校验）实现对该输入行为等价，两代实现下均绿。
func TestResourceLostInvalidEventIgnored(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:desktop:agent-desktop")
	l := h.insertLeaseForToken(t, agent, "mac1", "desktop:agent-desktop")

	h.g.handleResourceLost("mac1", proto.WSMessage{
		Type:     proto.WSResourceLost,
		Device:   "mac1",
		LeaseID:  l.ID,
		Resource: "browser:webbridge:work",
	})
	h.g.handleResourceLost("mac1", proto.WSMessage{
		Type:    proto.WSResourceLost,
		Device:  "mac1",
		LeaseID: l.ID,
	})
	l2, err := h.g.getLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if l2.ReleasedAt != nil || l2.ReclaimPendingAt != nil || l2.ReclaimReason != "" {
		t.Fatalf("invalid resource_lost event must be ignored, released=%v pending=%v reason=%s",
			l2.ReleasedAt, l2.ReclaimPendingAt, l2.ReclaimReason)
	}
}
