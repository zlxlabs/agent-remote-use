package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func readResourceRow(t *testing.T, h *harness, device, resource string) (state, reason, detail string) {
	t.Helper()
	err := h.g.db.QueryRow(
		`SELECT state, reason, IFNULL(detail, '') FROM resource_states WHERE device = ? AND resource = ?`,
		device, resource,
	).Scan(&state, &reason, &detail)
	if err == sql.ErrNoRows {
		return lease.StateAvailable, "", ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return state, reason, detail
}

func pendingLease(t *testing.T, h *harness, agent, resource, reason, reclaimID string) string {
	t.Helper()
	leaseID := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resource": resource,
	}, http.StatusOK))
	markLeasePending(t, h, leaseRawID(leaseID), reason)
	seedReclaimID(t, h, "mac1", reclaimID, resource)
	return leaseID
}

func TestHelloReadinessIsStoredBeforeOnlineAndSurvivesBootReset(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	if err := h.g.writeToolUnavailable("mac1", "echo", "stale prior boot reason"); err != nil {
		t.Fatal(err)
	}
	agent := h.createAgent(t, "mac1:echo")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeToken}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello := proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_start_failed", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo"},
		ResourceReadiness: []proto.ResourceReadiness{{
			Resource: "echo", Ready: false, Reason: "current boot start failure", Seq: 1,
		}},
	}
	payload, err := json.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, payload); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil || reply.Type != "hello_ok" {
		t.Fatalf("hello reply=%+v err=%v", reply, err)
	}
	state, reason, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateToolUnavail || reason != "current boot start failure" {
		t.Fatalf("hello readiness state=%q reason=%q; want tool_unavailable with current hello reason", state, reason)
	}
	acquire := acquireBody(t, h, agent, map[string]any{
		"holder": "t", "device": "mac1", "resource": "echo",
	}, http.StatusServiceUnavailable)
	if got := errCode(t, acquire); got != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("first acquire after online error=%s want %s body=%s", got, proto.DEVICE_UNAVAILABLE, acquire)
	}
}

func TestCleanProvenHealthFailWritesToolUnavailable(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "desktop:agent-desktop", "desktop:cua")
	a := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:desktop:cua")
	leaseID := pendingLease(t, h, a, "desktop:cua", proto.ReclaimRelease, "rcl_health")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"desktop:cua"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_health",
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "desktop:cua", Clean: proto.CleanProven, Ready: false,
			FailedStep: proto.ReclaimStepHealth, Reason: "surface_read", Seq: 3,
		}},
	})
	state, reason, _ := readResourceRow(t, h, "mac1", "desktop:cua")
	if state != lease.StateToolUnavail {
		t.Fatalf("cua state=%q want %s", state, lease.StateToolUnavail)
	}
	if !strings.Contains(reason, "surface_read") {
		t.Fatalf("cua reason=%q want tool cause", reason)
	}
	desk, _, _ := readResourceRow(t, h, "mac1", "desktop:agent-desktop")
	if desk != lease.StateAvailable {
		t.Fatalf("desktop state=%q want available", desk)
	}
	acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "desktop:agent-desktop"}, http.StatusOK)
	raw := acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resource": "desktop:cua"}, http.StatusServiceUnavailable)
	if got := errCode(t, raw); got != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("cua acquire error=%s want %s body=%s", got, proto.DEVICE_UNAVAILABLE, raw)
	}
}

func TestAdapterCleanupFailQuarantinesWithFailedStep(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	leaseID := pendingLease(t, h, a, "echo", proto.ReclaimRelease, "rcl_cleanup")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"echo"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_cleanup",
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "echo", Clean: proto.CleanUnknown, Ready: false,
			FailedStep: proto.ReclaimStepAdapterCleanup, Reason: "cleanup failed", Seq: 2,
		}},
	})
	state, _, detail := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateQuarantined {
		t.Fatalf("state=%q want quarantined", state)
	}
	if !strings.Contains(detail, proto.ReclaimStepAdapterCleanup) {
		t.Fatalf("detail=%q want failed_step %s", detail, proto.ReclaimStepAdapterCleanup)
	}
}

func TestReadyFrameDoesNotClearQuarantined(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	if err := h.g.writeQuarantined("mac1", "echo", quarantineReclaimFailed, "lse_q", "boom", false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.applyResourceReadiness("mac1", "", []proto.ResourceReadiness{{
		Resource: "echo", Ready: false, Seq: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	h.g.applyResourceReadiness("mac1", "", []proto.ResourceReadiness{{
		Resource: "echo", Ready: true, Seq: 4,
	}})
	state, _, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateQuarantined {
		t.Fatalf("state=%q want quarantined", state)
	}
}

func TestReadyFrameRestoresToolUnavailable(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	if _, err := h.g.applyResourceReadiness("mac1", "", []proto.ResourceReadiness{{
		Resource: "echo", Ready: false, Reason: "daemon down", Seq: 2,
	}}); err != nil {
		t.Fatal(err)
	}
	raw := acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusServiceUnavailable)
	if got := errCode(t, raw); got != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("blocked acquire error=%s want %s", got, proto.DEVICE_UNAVAILABLE)
	}
	h.g.applyResourceReadiness("mac1", "", []proto.ResourceReadiness{{
		Resource: "echo", Ready: true, Seq: 3,
	}})
	state, _, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateAvailable {
		t.Fatalf("state=%q want available", state)
	}
	acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK)
}

func TestStaleReadinessDoesNotOverrideReclaim(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	leaseID := pendingLease(t, h, a, "echo", proto.ReclaimRelease, "rcl_seq")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"echo"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_seq",
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "echo", Clean: proto.CleanProven, Ready: false,
			FailedStep: proto.ReclaimStepHealth, Reason: "timeout", Seq: 8,
		}},
	})
	h.g.applyResourceReadiness("mac1", "", []proto.ResourceReadiness{{
		Resource: "echo", Ready: true, Seq: 5,
	}})
	state, _, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateToolUnavail {
		t.Fatalf("state=%q want tool_unavailable after stale ready frame", state)
	}
}

func TestRestartDesktopStillQuarantinesWhenClean(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "desktop:agent-desktop")
	a := h.createAgent(t, "mac1:desktop:agent-desktop")
	leaseID := pendingLease(t, h, a, "desktop:agent-desktop", proto.ReclaimRestart, "rcl_restart")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRestart, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"desktop:agent-desktop"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_restart",
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "desktop:agent-desktop", Clean: proto.CleanProven, Ready: true, Seq: 1,
		}},
	})
	state, reason, _ := readResourceRow(t, h, "mac1", "desktop:agent-desktop")
	if state != lease.StateQuarantined || reason != proto.ReclaimRestart {
		t.Fatalf("state=%q reason=%q want quarantined/%s", state, reason, proto.ReclaimRestart)
	}
}

func TestLegacyFailedResourcesStillQuarantine(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	leaseID := pendingLease(t, h, a, "echo", proto.ReclaimRelease, "rcl_legacy")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"echo"}, FailedResources: []string{"echo"},
		Status: proto.ReclaimOK, ReclaimID: "rcl_legacy", Error: "health check: boom",
	})
	state, _, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateQuarantined {
		t.Fatalf("legacy failed list state=%q want quarantined", state)
	}
}

func TestDeviceStatusWSAppliesResourceReadiness(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	if _, err := h.g.applyResourceReadiness("mac1", "", []proto.ResourceReadiness{{
		Resource: "echo", Ready: false, Reason: "daemon down", Seq: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeTok}}
	conn, _, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(h.url, "http://")+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_ready", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := json.Marshal(proto.WSMessage{
		Type: proto.WSDeviceStatus, Status: proto.DeviceOnline,
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, st); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		state, _, _ := readResourceRow(t, h, "mac1", "echo")
		if state == lease.StateAvailable {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	state, _, _ := readResourceRow(t, h, "mac1", "echo")
	t.Fatalf("ws device_status readiness state=%q want available", state)
}

func TestRevalidateProvenUnreadyWritesToolUnavailable(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	if err := h.g.setResourceState("mac1", "echo", lease.StateDraining); err != nil {
		t.Fatal(err)
	}
	seedReclaimID(t, h, "mac1", "rcl_reval", "echo")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRevalidate,
		Device: "mac1", Resources: []string{"echo"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_reval",
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "echo", Clean: proto.CleanProven, Ready: false,
			FailedStep: proto.ReclaimStepHealth, Reason: "daemon down", Seq: 4,
		}},
	})
	state, reason, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateToolUnavail {
		t.Fatalf("revalidate state=%q want tool_unavailable", state)
	}
	if !strings.Contains(reason, "daemon down") {
		t.Fatalf("reason=%q want tool cause", reason)
	}
}

func TestNewBootReadyFrameRestoresAfterHighSeq(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	if err := h.g.writeToolUnavailable("mac1", "echo", "daemon down"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeTok}}
	wsURL := "ws://" + strings.TrimPrefix(h.url, "http://") + "/v1/node/ws"
	conn1, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	hello1, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_old", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn1.Write(ctx, websocket.MessageText, hello1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn1.Read(ctx); err != nil {
		t.Fatal(err)
	}
	st1, err := json.Marshal(proto.WSMessage{
		Type: proto.WSDeviceStatus, Status: proto.DeviceOnline,
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: false, Seq: 50, Reason: "old"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn1.Write(ctx, websocket.MessageText, st1); err != nil {
		t.Fatal(err)
	}
	_ = conn1.Close(websocket.StatusNormalClosure, "")
	conn2, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close(websocket.StatusNormalClosure, "")
	hello2, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_new", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn2.Write(ctx, websocket.MessageText, hello2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn2.Read(ctx); err != nil {
		t.Fatal(err)
	}
	st2, err := json.Marshal(proto.WSMessage{
		Type: proto.WSDeviceStatus, Status: proto.DeviceOnline,
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn2.Write(ctx, websocket.MessageText, st2); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		state, _, _ := readResourceRow(t, h, "mac1", "echo")
		if state == lease.StateAvailable {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	state, _, _ := readResourceRow(t, h, "mac1", "echo")
	t.Fatalf("after new boot seq=1 ready state=%q want available", state)
}

// 真实回收与 hello 写出的同类状态，在网关重启后仍按持久化来源区别处理。
func TestNewBootClearsOnlyBootScopedToolUnavailable(t *testing.T) {
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := startGatewayAt(t, dir)
	h.admin = admin
	token := h.addDevice(t, "mac1")
	const desktop = "desktop:cua"
	hello := func(h *harness, boot string, failures ...proto.ResourceReadiness) {
		t.Helper()
		dialReadinessBoot(t, h, token, proto.WSMessage{
			Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: boot, InflightDispatchIDs: []string{},
			ResourceAdapters: map[string]string{
				desktop: "cua", "echo": "echo", "exec": "exec", lease.ResourceDesktop: "desktop",
			},
			ResourceReadiness: failures,
		})
	}
	hello(h, "boot_old",
		proto.ResourceReadiness{Resource: "echo", Reason: "old echo failure", Seq: 1},
		proto.ResourceReadiness{Resource: "exec", Reason: "old exec failure", Seq: 1},
	)
	a := h.createAgent(t, "mac1:"+desktop)
	id := pendingLease(t, h, a, desktop, proto.ReclaimRelease, "rcl_boot")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, Device: "mac1", BootID: "boot_old",
		LeaseID: leaseRawID(id), ReclaimID: "rcl_boot", Resources: []string{desktop}, Status: proto.ReclaimOK,
		ResourceVerdicts: []proto.ResourceVerdict{{Resource: desktop, Clean: proto.CleanProven, Reason: "surface_read", Seq: 9}},
	})
	if err := h.g.writeQuarantined("mac1", lease.ResourceDesktop, quarantineReclaimFailed, "lse_q", "boom", false); err != nil {
		t.Fatal(err)
	}
	assertState := func(h *harness, resource, wantState, wantReason string) {
		t.Helper()
		state, reason, _ := readResourceRow(t, h, "mac1", resource)
		if state != wantState || reason != wantReason {
			t.Fatalf("%s state=%q reason=%q, want %q/%q", resource, state, reason, wantState, wantReason)
		}
	}
	assertState(h, desktop, lease.StateToolUnavail, "surface_read")
	assertState(h, "echo", lease.StateToolUnavail, "old echo failure")
	assertState(h, "exec", lease.StateToolUnavail, "old exec failure")
	closeGateway(t, h)

	h = startGatewayAt(t, dir)
	hello(h, "boot_new",
		proto.ResourceReadiness{Resource: desktop, Reason: "adapter start failure", Seq: 1},
		proto.ResourceReadiness{Resource: "exec", Reason: "new exec failure", Seq: 1},
	)
	assertState(h, desktop, lease.StateToolUnavail, "surface_read")
	assertState(h, "echo", lease.StateAvailable, "")
	assertState(h, "exec", lease.StateToolUnavail, "new exec failure")
	assertState(h, lease.ResourceDesktop, lease.StateQuarantined, quarantineReclaimFailed)
	hello(h, "boot_next")
	assertState(h, desktop, lease.StateToolUnavail, "surface_read")
	assertState(h, "exec", lease.StateAvailable, "")
}

func TestLockedDeviceDoesNotWriteDesktopToolUnavailable(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "desktop:agent-desktop")
	if err := h.g.applyDeviceStatus("mac1", proto.DeviceLocked, "screen locked", false); err != nil {
		t.Fatal(err)
	}
	h.g.applyResourceReadiness("mac1", "boot_lock", []proto.ResourceReadiness{{
		Resource: "echo", Ready: true, Seq: 1,
	}})
	state, _, _ := readResourceRow(t, h, "mac1", "desktop:agent-desktop")
	if state == lease.StateToolUnavail {
		t.Fatalf("locked desktop state=%q, must not be tool_unavailable", state)
	}
}

func TestReadyFrameDoesNotClearDraining(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	if err := h.g.setResourceState("mac1", "echo", lease.StateDraining); err != nil {
		t.Fatal(err)
	}
	h.g.applyResourceReadiness("mac1", "", []proto.ResourceReadiness{{
		Resource: "echo", Ready: true, Seq: 1,
	}})
	state, _, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateDraining {
		t.Fatalf("state=%q want draining", state)
	}
}

// 桌面资源经回收判定进入 tool_unavailable 后，设备恢复 online 时的 ready
// 帧能把它恢复为 available 并可重新申请；不需要管理员介入。
func TestDesktopToolUnavailableRecoversOnReadyFrame(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "desktop:agent-desktop")
	a := h.createAgent(t, "mac1:desktop:agent-desktop")
	leaseID := pendingLease(t, h, a, "desktop:agent-desktop", proto.ReclaimRelease, "rcl_desk")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"desktop:agent-desktop"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_desk",
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "desktop:agent-desktop", Clean: proto.CleanProven, Ready: false,
			FailedStep: proto.ReclaimStepHealth, Reason: "surface_read", Seq: 2,
		}},
	})
	state, _, _ := readResourceRow(t, h, "mac1", "desktop:agent-desktop")
	if state != lease.StateToolUnavail {
		t.Fatalf("desktop state=%q want %s", state, lease.StateToolUnavail)
	}
	raw := acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resource": "desktop:agent-desktop"}, http.StatusServiceUnavailable)
	if got := errCode(t, raw); got != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("blocked acquire error=%s want %s", got, proto.DEVICE_UNAVAILABLE)
	}
	h.g.applyResourceReadiness("mac1", "", []proto.ResourceReadiness{{
		Resource: "desktop:agent-desktop", Ready: true, Seq: 3,
	}})
	state, _, _ = readResourceRow(t, h, "mac1", "desktop:agent-desktop")
	if state != lease.StateAvailable {
		t.Fatalf("desktop state=%q want available after ready frame", state)
	}
	acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "desktop:agent-desktop"}, http.StatusOK)
}

// 启动代故障行被回收判定覆盖后升级为回收行（detail=reclaim_readiness）：
// 新启动代的 hello 不得清除该行，资源在新就绪帧前不可授予。
func TestReclaimWriteOverBootRowSurvivesNewBoot(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	leaseID := pendingLease(t, h, a, "echo", proto.ReclaimRelease, "rcl_over")
	if err := h.g.writeToolUnavailable("mac1", "echo", "boot failure"); err != nil {
		t.Fatal(err)
	}
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"echo"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_over",
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "echo", Clean: proto.CleanProven, Ready: false,
			FailedStep: proto.ReclaimStepHealth, Reason: "surface_read", Seq: 1,
		}},
	})
	state, _, detail := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateToolUnavail || detail != reclaimReadinessDetail {
		t.Fatalf("reclaim over boot row state=%q detail=%q want %s/%s",
			state, detail, lease.StateToolUnavail, reclaimReadinessDetail)
	}
	dialReadinessBoot(t, h, token, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_new",
		ResourceAdapters: map[string]string{"echo": "echo"}, InflightDispatchIDs: []string{},
	})
	state, _, _ = readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateToolUnavail {
		t.Fatalf("after new boot reset state=%q want %s", state, lease.StateToolUnavail)
	}
	raw := acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusServiceUnavailable)
	if got := errCode(t, raw); got != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("acquire after new boot error=%s want %s body=%s", got, proto.DEVICE_UNAVAILABLE, raw)
	}
}

func TestResourceReadinessDiscardsOldBootFrameBeforeComparingSequence(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	for _, boot := range []string{"old-boot", "new-boot"} {
		dialReadinessBoot(t, h, token, proto.WSMessage{
			Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: boot,
			ResourceAdapters: map[string]string{"echo": "echo"}, InflightDispatchIDs: []string{},
		})
	}
	report := func(boot string, ready bool, seq int64) {
		t.Helper()
		if _, err := h.g.applyResourceReadiness("mac1", boot, []proto.ResourceReadiness{{Resource: "echo", Ready: ready, Seq: seq}}); err != nil {
			t.Fatal(err)
		}
	}
	report("new-boot", false, 1)
	report("old-boot", true, 100)
	assertResourceState(t, h, "mac1", "echo", lease.StateToolUnavail)
	report("new-boot", true, 2)
	if state, _, _ := readResourceRow(t, h, "mac1", "echo"); state != lease.StateAvailable {
		t.Fatalf("new-boot ready frame did not restore availability: %q", state)
	}
}

// releaseEchoInFlight 通过真实 WS 流程把 echo 租约整租归还并推进到回收在飞
// （echo 已置 draining、ReclaimID 已登记、回执未回），返回租约 ID 与回收下发帧。
func releaseEchoInFlight(t *testing.T, h *harness, a, token string, node *fakeNodeConn) (string, proto.WSMessage) {
	t.Helper()
	leaseID := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resource": "echo",
	}, http.StatusOK))
	if grant := node.readFrame(t, "acquire grant"); grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" {
		t.Fatalf("frame=%+v want grant lease_update", grant)
	}
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseID}, http.StatusOK)
	if release := node.readFrame(t, "release"); release.Type != proto.WSLeaseUpdate || release.Op != "release" {
		t.Fatalf("frame=%+v want release lease_update", release)
	}
	reclaim := node.readFrame(t, "reclaim dispatch")
	if reclaim.Type != proto.WSReclaim || reclaim.ReclaimID == "" || reclaim.LeaseID != leaseRawID(leaseID) ||
		!slices.Equal(reclaim.LeaseResources, []string{"echo"}) {
		t.Fatalf("frame=%+v want reclaim [echo] for %s", reclaim, leaseRawID(leaseID))
	}
	assertResourceState(t, h, "mac1", "echo", lease.StateDraining)
	return leaseID, reclaim
}

// A6：回收在飞（draining）期间穿插的普通 device_status 帧（序号更高）不得推进
// 就绪序号，否则异步应用的清洁回收判定（打点序号较小）会被当过期帧丢弃，
// 资源卡死 draining 而回收日志仍报 ok。判定通过后资源必须回到 available、
// 占用解除、租约不再待回收、资源可立即重新申请。
func TestStatusFrameDuringReclaimDoesNotVetoCleanVerdict(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo"})
	a := h.createAgent(t, "mac1:echo")
	leaseID, reclaim := releaseEchoInFlight(t, h, a, token, node)
	// 节点共享就绪序号：状态帧 10 在回收判定 9 打点之后由节点发出，但网关对
	// reclaim_result 异步应用，状态帧（同步处理）可以先落库。
	node.send(t, proto.WSMessage{
		Type: proto.WSDeviceStatus, Status: proto.DeviceOnline,
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 10}},
	})
	node.sendStatusBarrier(t, h, "mac1")
	assertResourceState(t, h, "mac1", "echo", lease.StateDraining)
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: reclaim.Reason, LeaseID: reclaim.LeaseID, Device: "mac1",
		ReclaimID: reclaim.ReclaimID, Status: proto.ReclaimOK,
		ResourceVerdicts: []proto.ResourceVerdict{{Resource: "echo", Clean: proto.CleanProven, Ready: true, Seq: 9}},
	})
	if state, _, _ := readResourceRow(t, h, "mac1", "echo"); state != lease.StateAvailable {
		t.Fatalf("after clean verdict state=%q; want available", state)
	}
	var pending, released sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT l.reclaim_pending_at, r.released_at FROM leases l
		JOIN lease_resources r ON r.lease_id = l.id AND r.resource = 'echo' WHERE l.id = ?`,
		leaseRawID(leaseID)).Scan(&pending, &released); err != nil {
		t.Fatal(err)
	}
	if pending.Valid || !released.Valid {
		t.Fatalf("after clean verdict reclaim_pending=%v released=%v; want occupancy finished", pending, released)
	}
	// sendStatusBarrier 留下的 locked 设备状态会让授予闸拒绝；恢复 online 后
	// 再验证资源可立即重新申请。waitStatus 轮询即 online 帧处理完的同步点。
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK)
}

// A6 反向：draining 行上的普通状态帧同样不得推进序号挡住「清洁未证明」的
// 回收判定；判定接受后资源进隔离，不得留在 draining。
func TestStatusFrameDuringReclaimDoesNotVetoFailedVerdict(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo"})
	a := h.createAgent(t, "mac1:echo")
	_, reclaim := releaseEchoInFlight(t, h, a, token, node)
	node.send(t, proto.WSMessage{
		Type: proto.WSDeviceStatus, Status: proto.DeviceOnline,
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: false, Reason: "probe flake", Seq: 10}},
	})
	node.sendStatusBarrier(t, h, "mac1")
	assertResourceState(t, h, "mac1", "echo", lease.StateDraining)
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: reclaim.Reason, LeaseID: reclaim.LeaseID, Device: "mac1",
		ReclaimID: reclaim.ReclaimID, Status: proto.ReclaimOK,
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "echo", Clean: proto.CleanUnknown, Ready: false,
			FailedStep: proto.ReclaimStepAdapterCleanup, Reason: "cleanup failed", Seq: 9,
		}},
	})
	assertResourceState(t, h, "mac1", "echo", lease.StateQuarantined)
}

// A6：回收完成日志按实际落库结果输出。判定缺失的目标（webbridge work 未出现在
// ResourceVerdicts）残留 draining、租约仍待回收时，日志必须报 reclaim incomplete
// 而不是 reclaim ok。
func TestReclaimLogReflectsResourcesLeftDraining(t *testing.T) {
	h := startGateway(t)
	const work = "browser:webbridge:work"
	token := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", token, map[string]string{work: "webbridge", "echo": "echo"})
	a := h.createAgent(t, "mac1:"+work, "mac1:echo")
	leaseID := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resources": []string{work, "echo"},
	}, http.StatusOK))
	if grant := node.readFrame(t, "acquire grant"); grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" {
		t.Fatalf("frame=%+v want grant lease_update", grant)
	}
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseID}, http.StatusOK)
	if release := node.readFrame(t, "release"); release.Type != proto.WSLeaseUpdate || release.Op != "release" {
		t.Fatalf("frame=%+v want release lease_update", release)
	}
	reclaim := node.readFrame(t, "reclaim dispatch")
	if reclaim.Type != proto.WSReclaim || reclaim.ReclaimID == "" ||
		!slices.Equal(reclaim.LeaseResources, []string{work, "echo"}) {
		t.Fatalf("frame=%+v want reclaim [%s echo]", reclaim, work)
	}
	logBuf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(logBuf)
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: reclaim.Reason, LeaseID: reclaim.LeaseID, Device: "mac1",
		ReclaimID: reclaim.ReclaimID, Status: proto.ReclaimOK,
		ResourceVerdicts: []proto.ResourceVerdict{{Resource: "echo", Clean: proto.CleanProven, Ready: true, Seq: 2}},
	})
	log.SetOutput(prev)
	logs := logBuf.String()
	if !strings.Contains(logs, "reclaim incomplete") || strings.Contains(logs, "reclaim ok") {
		t.Fatalf("reclaim log=%q; want incomplete without reclaim ok", logs)
	}
	assertResourceState(t, h, "mac1", work, lease.StateDraining)
	if state, _, _ := readResourceRow(t, h, "mac1", "echo"); state != lease.StateAvailable {
		t.Fatalf("echo state=%q; want available", state)
	}
	var pending sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = ?`, leaseRawID(leaseID)).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if !pending.Valid {
		t.Fatal("lease reclaim-pending cleared although a resource is left draining")
	}
}

func TestReadinessWaitsForReclaimAndDiscardsOldFrames(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo"})
	agent := h.createAgent(t, "mac1:echo")
	leaseID, reclaim := releaseEchoInFlight(t, h, agent, token, node)
	if _, err := h.g.applyResourceReadiness("mac1", "boot_inflight", []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 20}}); err != nil {
		t.Fatal(err)
	}
	assertResourceState(t, h, "mac1", "echo", lease.StateDraining)
	// The ignored frame must not veto this earlier, verified reclaim result.
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: reclaim.Reason, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"echo"}, ReclaimID: reclaim.ReclaimID,
		BootID: "boot_inflight", Status: proto.ReclaimOK,
		ResourceVerdicts: []proto.ResourceVerdict{{Resource: "echo", Clean: proto.CleanProven, Ready: false, FailedStep: proto.ReclaimStepHealth, Reason: "offline", Seq: 11}},
	})
	assertResourceState(t, h, "mac1", "echo", lease.StateToolUnavail)
	if _, err := h.g.applyResourceReadiness("mac1", "boot_inflight", []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 10}}); err != nil {
		t.Fatal(err)
	}
	assertResourceState(t, h, "mac1", "echo", lease.StateToolUnavail)
	if _, err := h.g.applyResourceReadiness("mac1", "boot_inflight", []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 12}}); err != nil {
		t.Fatal(err)
	}
	if state, _, _ := readResourceRow(t, h, "mac1", "echo"); state != lease.StateAvailable {
		t.Fatalf("next ready state=%s, want available", state)
	}
}

func TestReadinessRecoveryPumpsWaitingQueue(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	peer, _ := dialReadinessBoot(t, h, token, proto.WSMessage{Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_queue", InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo"}})
	defer peer.conn.Close(websocket.StatusNormalClosure, "")
	id, err := h.g.lookupToken(h.createAgent(t, "mac1:echo"))
	if err != nil {
		t.Fatal(err)
	}
	h.g.mu.Lock()
	sess := h.g.conns["mac1"]
	h.g.mu.Unlock()
	msg := proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Reason: "offline", Seq: 1}}}
	if err := h.g.applyWSDeviceStatus(sess, msg); err != nil {
		t.Fatal(err)
	}
	entry := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: id.tokenID, wants: []string{"echo"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
	h.g.mu.Lock()
	h.g.enqueueLocked(entry)
	h.g.mu.Unlock()
	for seq := int64(2); seq < 12; seq++ {
		msg.ResourceReadiness[0].Seq = seq
		if err := h.g.applyWSDeviceStatus(sess, msg); err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-entry.ch:
			t.Fatalf("unchanged frame advanced queue: %+v", result)
		default:
		}
	}
	msg.ResourceReadiness[0] = proto.ResourceReadiness{Resource: "echo", Ready: true, Seq: 12}
	if err := h.g.applyWSDeviceStatus(sess, msg); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-entry.ch:
		if result.err != nil || result.l == nil {
			t.Fatalf("queue result=%+v", result)
		}
	default:
		t.Fatal("recovery did not grant waiting request")
	}
	// A reconnect may restore readiness in hello before any periodic frame.
	// The hello path must itself pump the queue, even though its persistence
	// wrapper does not return the restoration flag.
	h2 := startGateway(t)
	token2 := h2.addDevice(t, "mac1")
	if err := h2.g.persistToolUnavailable(h2.g.db, "mac1", "echo", "offline", true); err != nil {
		t.Fatal(err)
	}
	waiter, err := h2.g.lookupToken(h2.createAgent(t, "mac1:echo"))
	if err != nil {
		t.Fatal(err)
	}
	queued := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: waiter.tokenID, wants: []string{"echo"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
	h2.g.mu.Lock()
	h2.g.enqueueLocked(queued)
	h2.g.mu.Unlock()
	peer2, _ := dialReadinessBoot(t, h2, token2, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_recovery", InflightDispatchIDs: []string{},
		ResourceAdapters:  map[string]string{"echo": "echo"},
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 1}},
	})
	defer peer2.conn.Close(websocket.StatusNormalClosure, "")
	select {
	case result := <-queued.ch:
		if result.err != nil || result.l == nil {
			t.Fatalf("hello recovery queue result=%+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hello recovery did not grant waiting request")
	}

}
