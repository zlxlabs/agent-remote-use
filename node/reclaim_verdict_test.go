package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cuadecl "github.com/zlxlabs/agent-remote-use/adapter/cua/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestReclaimVerdictHealthFailIsProvenNotFailed(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.up.healthErr = proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read")
	h.grant("L1", "echo", 60, 1)
	if err := os.MkdirAll(filepath.Join(dir, "leases", "L1"), 0o700); err != nil {
		t.Fatal(err)
	}
	res := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if res.Status != proto.ReclaimOK {
		t.Fatalf("status=%s err=%s want ok", res.Status, res.Error)
	}
	if len(res.ResourceVerdicts) != 1 {
		t.Fatalf("verdicts=%v", res.ResourceVerdicts)
	}
	v := res.ResourceVerdicts[0]
	if v.Resource != "echo" || v.Clean != proto.CleanProven || v.Ready || v.FailedStep != proto.ReclaimStepHealth {
		t.Fatalf("verdict=%+v want proven/health/not ready", v)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"resource_verdicts"`) || !strings.Contains(string(raw), `"clean":"proven"`) {
		t.Fatalf("producer JSON missing verdicts: %s", raw)
	}
	if !strings.Contains(string(raw), `"failed_step":"health"`) {
		t.Fatalf("producer JSON missing health failed_step: %s", raw)
	}
}

func TestReclaimHealthSeparatesHeadlessAndDesktop(t *testing.T) {
	for _, interactive := range []bool{true, false} {
		deviceReason := "session not interactive"
		if interactive {
			deviceReason = "screen locked"
		}
		t.Run(deviceReason, func(t *testing.T) {
			exec := &recoveringHealthInvoker{}
			probes := 0
			n, err := New(Config{
				GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: t.TempDir(),
				Adapters: map[string]Invoker{execResource: exec, lease.ResourceDesktop: &recoveringHealthInvoker{}},
				AllowFS:  true,
				Probe: &Probe{
					SessionState: func() (sessionState, error) {
						probes++
						return sessionState{ID: 1, Interactive: interactive}, nil
					},
					Locked: func() (bool, error) { return true, nil },
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, status, reason string
				resources, unready   []string
				execErr              error
				wantProbes           int
			}{
				{name: "exec", resources: []string{execResource}, status: proto.ReclaimOK},
				{name: "fs", resources: []string{lease.ResourceFS}, status: proto.ReclaimOK},
				{name: "unhealthy exec", resources: []string{execResource}, status: proto.ReclaimOK, reason: "exec unhealthy", unready: []string{execResource}, execErr: errors.New("exec unhealthy")},
				{name: "desktop", resources: []string{lease.ResourceDesktop}, status: proto.ReclaimDraining, reason: deviceReason, wantProbes: 1},
				{name: "mixed", resources: []string{lease.ResourceDesktop, execResource}, status: proto.ReclaimOK, reason: deviceReason, unready: []string{lease.ResourceDesktop}, wantProbes: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					probes = 0
					exec.setHealthError(tc.execErr)
					status, reason, unready := n.inspectHealth(tc.resources)
					if status != tc.status || strings.TrimPrefix(reason, "health check: ") != tc.reason || !slices.Equal(unready, tc.unready) || probes != tc.wantProbes {
						t.Fatalf("inspectHealth(%v)=(%q,%q,%v), device probes=%d; want (%q,%q,%v), probes=%d", tc.resources, status, reason, unready, probes, tc.status, tc.reason, tc.unready, tc.wantProbes)
					}
				})
			}
		})
	}
}

func TestLockedExecReclaimSendsOKFrame(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: t.TempDir(), AllowExec: true,
		StatusTicks: make(chan struct{}),
		Probe: &Probe{
			SessionState: func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil },
			Locked:       func() (bool, error) { return true, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gateway, nodeConn := newStatusLoopTestConns(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = n.serve(ctx, nodeConn, func(msg proto.WSMessage) error { return writeWS(nodeConn, msg) })
	}()
	defer func() {
		cancel()
		_ = gateway.CloseNow()
		_ = nodeConn.CloseNow()
		<-done
	}()
	var frame proto.WSMessage
	if err := readWS(ctx, gateway, &frame); err != nil || frame.Type != proto.WSDeviceStatus || frame.Status != proto.DeviceLocked {
		t.Fatalf("want locked device status on the wire, got %s/%s, err=%v", frame.Type, frame.Status, err)
	}
	resources := []string{execResource}
	if err := writeWS(gateway, proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: resources, RemainingSeconds: 60, Seq: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := writeWS(gateway, proto.WSMessage{Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1", LeaseResources: resources, Reason: proto.ReclaimRelease}); err != nil {
		t.Fatal(err)
	}
	var result proto.WSMessage
	if err := readWS(ctx, gateway, &result); err != nil {
		t.Fatal(err)
	}
	if result.Type != "reclaim_result" || result.LeaseID != "L1" || result.Status != "ok" || len(result.FailedResources) != 0 {
		t.Fatalf("reclaim frame=%+v, want ok for L1 with no failed resources", result)
	}
	if vs := result.ResourceVerdicts; len(vs) != 1 || vs[0].Resource != execResource || vs[0].Clean != proto.CleanProven || !vs[0].Ready {
		t.Fatalf("wire verdicts=%+v, want exec proven and ready", vs)
	}
}

func TestMobileReclaimHealthIsIndependent(t *testing.T) {
	resources := []string{"ios-sim", "android-emu", "android-phone", "ios-sim:target-1"}
	desktopFailures := []error{
		proto.NewError(proto.TOOL_UNAVAILABLE, "agent-desktop unavailable"),
		proto.NewError(proto.PERMISSION_MISSING, "agent-desktop permission missing"),
	}
	for _, resource := range resources {
		for _, desktopFailure := range desktopFailures {
			failureCode := desktopFailure.(*proto.Error).Code
			t.Run(resource+"/"+failureCode, func(t *testing.T) {
				inv := &recoveringHealthInvoker{err: proto.NewError(proto.TOOL_UNAVAILABLE, "mobile resource unavailable")}
				n, err := New(Config{
					GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
					Adapters: map[string]Invoker{resource: inv},
					Probe: &Probe{
						SessionState:  func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil },
						DesktopHealth: func() error { return desktopFailure },
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				status, reason, unready := n.inspectHealth([]string{resource})
				if status != proto.ReclaimOK || !strings.Contains(reason, "mobile resource unavailable") || len(unready) != 1 || unready[0] != resource {
					t.Fatalf("inspectHealth(%q)=(%q,%q,%v), want independent unready resource", resource, status, reason, unready)
				}
				inv.setHealthError(nil)
				status, reason, unready = n.inspectHealth([]string{resource})
				if status != proto.ReclaimOK || reason != "" || len(unready) != 0 {
					t.Fatalf("healthy inspectHealth(%q)=(%q,%q,%v), want OK and ready", resource, status, reason, unready)
				}
			})
		}
	}
}

func TestReclaimVerdictCleanupFailIsUnknown(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.up.mu.Lock()
	h.up.cleanupErrors = map[string]error{"echo": errors.New("cleanup failed")}
	h.up.mu.Unlock()
	h.grant("L1", "echo", 60, 1)
	if err := os.MkdirAll(filepath.Join(dir, "leases", "L1"), 0o700); err != nil {
		t.Fatal(err)
	}
	res := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if len(res.ResourceVerdicts) != 1 {
		t.Fatalf("verdicts=%v", res.ResourceVerdicts)
	}
	v := res.ResourceVerdicts[0]
	if v.Clean != proto.CleanUnknown || v.FailedStep != proto.ReclaimStepAdapterCleanup {
		t.Fatalf("verdict=%+v want unknown/adapter_cleanup", v)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"failed_step":"adapter_cleanup"`) {
		t.Fatalf("producer JSON missing adapter_cleanup: %s", raw)
	}
}

func TestStatusMessageCarriesResourceReadiness(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.up.healthErr = proto.NewError(proto.TOOL_UNAVAILABLE, "daemon down")
	if msg := h.n.statusMessage(); len(msg.ResourceReadiness) != 0 {
		t.Fatalf("untracked resource appeared in status frame: %+v", msg.ResourceReadiness)
	}
	h.grant("L1", "echo", 60, 1)
	if err := os.MkdirAll(filepath.Join(dir, "leases", "L1"), 0o700); err != nil {
		t.Fatal(err)
	}
	res := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if len(res.ResourceVerdicts) != 1 || res.ResourceVerdicts[0].Clean != proto.CleanProven || res.ResourceVerdicts[0].Ready {
		t.Fatalf("reclaim verdict=%+v, want clean proven and not ready", res.ResourceVerdicts)
	}
	msg := h.n.statusMessage()
	if msg.Type != proto.WSDeviceStatus {
		t.Fatalf("type=%s", msg.Type)
	}
	if msg.BootID == "" {
		t.Fatal("status missing boot_id")
	}
	found := false
	for _, item := range msg.ResourceReadiness {
		if item.Resource == "echo" {
			found = true
			if item.Ready || item.Seq <= res.ResourceVerdicts[0].Seq || !strings.Contains(item.Reason, "daemon down") {
				t.Fatalf("readiness=%+v want unready with newer seq and reason", item)
			}
		}
	}
	if !found {
		t.Fatalf("status missing echo readiness: %+v", msg.ResourceReadiness)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"resource_readiness"`) {
		t.Fatalf("status JSON missing resource_readiness: %s", raw)
	}
}

type recoveringHealthInvoker struct {
	mu  sync.Mutex
	err error
}

func (i *recoveringHealthInvoker) Invoke(string, []byte) ([]byte, error) { return []byte(`{}`), nil }

func (*recoveringHealthInvoker) NoSessionCleanupReason() string {
	return "test health invoker has no session cleanup"
}

func (i *recoveringHealthInvoker) Health() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.err
}

func (i *recoveringHealthInvoker) setHealthError(err error) {
	i.mu.Lock()
	i.err = err
	i.mu.Unlock()
}

func TestReclaimedUnreadyResourceRecoversThroughStatusFrame(t *testing.T) {
	resource := cuadecl.Declaration.Resource
	inv := &recoveringHealthInvoker{}
	ticks := make(chan struct{}, 1)
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{resource: inv}, StatusTicks: ticks,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 首帧不应包含未被回收判定为未就绪的资源；下面验证同一启动内的
	// 回收结果如何启用按需探活。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	frames := make(chan proto.WSMessage, 4)
	go func() {
		defer close(done)
		n.statusLoop(ctx, func(msg proto.WSMessage) error {
			frames <- msg
			return nil
		})
	}()
	select {
	case frame := <-frames:
		for _, item := range frame.ResourceReadiness {
			if item.Resource == resource {
				t.Fatalf("untracked resource appeared in regular status frame: %+v", item)
			}
		}
	case <-time.After(time.Second):
		cancel()
		<-done
		t.Fatal("status loop did not send its startup frame")
	}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{resource}, RemainingSeconds: 60, Seq: 1,
	}})
	inv.setHealthError(proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read"))
	var reclaimed proto.WSMessage
	n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1", Resources: []string{resource},
		LeaseResources: []string{resource}, Reason: proto.ReclaimRelease,
	}, func(msg proto.WSMessage) error { reclaimed = msg; return nil })
	if len(reclaimed.ResourceVerdicts) != 1 || reclaimed.ResourceVerdicts[0].Clean != proto.CleanProven || reclaimed.ResourceVerdicts[0].Ready {
		t.Fatalf("reclaim verdict=%+v, want clean proven and not ready", reclaimed.ResourceVerdicts)
	}
	inv.setHealthError(nil)
	ticks <- struct{}{}
	select {
	case frame := <-frames:
		found := false
		for _, item := range frame.ResourceReadiness {
			if item.Resource == resource {
				found = item.Ready && item.Seq > reclaimed.ResourceVerdicts[0].Seq
			}
		}
		if !found {
			t.Fatalf("recovery status frame=%+v, want newer ready report for %s", frame.ResourceReadiness, resource)
		}
	case <-time.After(time.Second):
		t.Fatal("status loop did not probe the reclaimed resource")
	}
	cancel()
	<-done
}

// 回收把 desktop:agent-desktop 判为 proven+unready 后，设备级故障期间就绪
// 通道绝不发任何桌面条目；设备恢复 online（DesktopHealth 通过）后报一次
// ready 解除 tool_unavailable，随后停止继续探。
func TestDesktopReclaimHealthRecoversWithoutDeviceStatusChange(t *testing.T) {
	health := &recoveringHealthInvoker{}
	health.setHealthError(proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read"))
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{lease.ResourceDesktop: health},
		Probe:    &Probe{DesktopHealth: health.Health},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{lease.ResourceDesktop}, RemainingSeconds: 60, Seq: 1,
	}})
	var reclaimed proto.WSMessage
	n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1", Resources: []string{lease.ResourceDesktop},
		LeaseResources: []string{lease.ResourceDesktop}, Reason: proto.ReclaimRelease,
	}, func(msg proto.WSMessage) error { reclaimed = msg; return nil })
	if len(reclaimed.ResourceVerdicts) != 1 {
		t.Fatalf("verdicts=%+v", reclaimed.ResourceVerdicts)
	}
	v := reclaimed.ResourceVerdicts[0]
	if v.Resource != lease.ResourceDesktop || v.Clean != proto.CleanProven || v.Ready || v.FailedStep != proto.ReclaimStepHealth {
		t.Fatalf("desktop verdict=%+v, want proven/health/not ready", v)
	}
	// 设备级 tool_unavailable 期间：桌面绝不以任何形式进就绪通道。
	failing := n.statusMessage()
	if item := desktopReadiness(t, failing); failing.Status != proto.DeviceOnline || item.Ready || item.Reason != "surface_read" || item.Seq <= v.Seq {
		t.Fatalf("frame=%+v, want online and newer not-ready desktop", failing)
	}
	// The repaired resource publishes ready without a device transition.
	health.setHealthError(nil)
	recovered := n.statusMessage()
	found := false
	for _, item := range recovered.ResourceReadiness {
		if item.Resource == lease.ResourceDesktop {
			found = item.Ready && item.Seq > v.Seq
		}
	}
	if !found {
		t.Fatalf("recovered frame=%+v, want newer ready for %s", recovered.ResourceReadiness, lease.ResourceDesktop)
	}
	// ready 上报后停止继续探：下一帧不再携带桌面条目。
	n.recordReadinessFrame(recovered.ResourceReadiness)
	health.setHealthError(proto.NewError(proto.PERMISSION_MISSING, "permission withdrawn"))
	if item := desktopReadiness(t, n.statusMessage()); item.Ready || item.Reason != "permission withdrawn" {
		t.Fatalf("desktop must remain monitored after recovery: %+v", item)
	}
}

// 插件断开（webbridge Health 失败）时，浏览器资源不得因为就绪通道被报成
// 未就绪：就绪通道只探节点自己上报过 not ready 的资源，未经回收判定的
// 浏览器资源永远不进 resource_readiness。
func TestDisconnectedBrowserToolNotReportedUnready(t *testing.T) {
	inv := &recoveringHealthInvoker{}
	inv.setHealthError(proto.NewError(proto.TOOL_UNAVAILABLE, "extension disconnected"))
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{"browser:webbridge": inv},
	})
	if err != nil {
		t.Fatal(err)
	}
	frame := n.statusMessage()
	for _, item := range frame.ResourceReadiness {
		if strings.HasPrefix(item.Resource, "browser:") {
			t.Fatalf("browser resource entered readiness channel without reclaim verdict: %+v", item)
		}
	}
}
