package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// device-clear-reports-cleared-before-node-result：admin device clear 在节点
// 结果未定时不得回报 cleared——节点重跑清理与健康检查是异步的，结果未回前
// 只能报 pending；节点结果失败时资源仍隔离（reclaim_result quarantined）。
// 改坏 routes_admin.go 的回报时机会红。
func TestDeviceClearReportsDeferredResourcesByDeviceState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                 string
		status               string
		resources            []string
		connected            bool
		wantPending          bool
		wantPendingResources []string
		wantSkippedReason    string
		wantSkippedResources []string
	}{
		{name: "locked desktop", status: proto.DeviceLocked, resources: []string{"desktop:agent-desktop"}, wantSkippedReason: "device locked", wantSkippedResources: []string{"desktop:agent-desktop"}},
		{name: "online with desktop fault", status: proto.DeviceOnline, resources: []string{"desktop:agent-desktop", "browser:webbridge:work"}, connected: true, wantPending: true, wantPendingResources: []string{"browser:webbridge:work", "desktop:agent-desktop"}},
		{name: "offline keeps existing response", status: proto.DeviceOffline, resources: []string{"desktop:agent-desktop"}, wantSkippedReason: "offline"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			h.addDevice(t, "mac1")
			var readiness []proto.ResourceReadiness
			if tc.status == proto.DeviceOnline {
				readiness = append(readiness, proto.ResourceReadiness{Resource: lease.ResourceDesktop, Seq: 1, Reason: "desktop down"})
			}
			if err := reportDeviceStatus(h.g, "mac1", tc.status, "test status", readiness...); err != nil {
				t.Fatal(err)
			}
			for _, resource := range tc.resources {
				if err := h.g.setResourceState("mac1", resource, lease.StateQuarantined); err != nil {
					t.Fatal(err)
				}
			}
			if tc.connected {
				writeReleased := make(chan struct{})
				close(writeReleased)
				sess := &wsSession{device: "mac1", writeEntered: make(chan struct{}, 1), blockWrite: writeReleased}
				h.g.mu.Lock()
				h.g.conns["mac1"] = sess
				h.g.mu.Unlock()
				t.Cleanup(func() {
					h.g.mu.Lock()
					if h.g.conns["mac1"] == sess {
						delete(h.g.conns, "mac1")
					}
					h.g.mu.Unlock()
				})
			}

			raw := h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
			var out struct {
				Pending []struct {
					Device    string   `json:"device"`
					Resources []string `json:"resources"`
				} `json:"pending"`
				Skipped []struct {
					Device    string   `json:"device"`
					Reason    string   `json:"reason"`
					Resources []string `json:"resources"`
				} `json:"skipped"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err, string(raw))
			}
			wantPendingCount := 0
			if tc.wantPending {
				wantPendingCount = 1
			}
			if len(out.Pending) != wantPendingCount || len(out.Pending) > 0 && (out.Pending[0].Device != "mac1" || !slices.Equal(out.Pending[0].Resources, tc.wantPendingResources)) {
				t.Fatalf("pending=%+v, want resources=%v; response=%s", out.Pending, tc.wantPendingResources, raw)
			}
			if tc.wantSkippedReason == "" {
				if len(out.Skipped) != 0 {
					t.Fatalf("unexpected skips for online device: %s", raw)
				}
			} else if len(out.Skipped) != 1 || out.Skipped[0].Device != "mac1" || out.Skipped[0].Reason != tc.wantSkippedReason || !slices.Equal(out.Skipped[0].Resources, tc.wantSkippedResources) {
				t.Fatalf("skipped=%+v, want reason=%q resources=%v; response=%s", out.Skipped, tc.wantSkippedReason, tc.wantSkippedResources, raw)
			}
		})
	}
}

func TestDeviceClearReportsPendingBeforeNodeResult(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	stopNode := startNode(t, h, "mac1")
	defer stopNode()
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', 'desktop:agent-desktop', 'quarantined', 0)`); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
	var out struct {
		Cleared []map[string]any `json:"cleared"`
		Pending []map[string]any `json:"pending"`
		Skipped []map[string]any `json:"skipped"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if len(out.Cleared) != 0 {
		t.Fatalf("clear must not claim cleared before the node result, got cleared=%v (%s)", out.Cleared, raw)
	}
	found := false
	for _, p := range out.Pending {
		if p["device"] == "mac1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("dispatched clear must be reported as pending, got %s", raw)
	}
	// 离线设备维持跳过语义；设备状态 online 但连接已断时如实报告跳过，
	// 不得 claim cleared。
	stopNode()
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	raw = h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]any{"all": true}, http.StatusOK)
	if !bytes.Contains(raw, []byte(proto.DeviceOffline)) {
		t.Fatalf("offline device must stay skipped, got %s", raw)
	}
	if bytes.Contains(raw, []byte(`"cleared":[{"device":"mac1"`)) {
		t.Fatalf("offline clear must not claim cleared, got %s", raw)
	}
}

// device-clear-reports-skipped-when-dispatch-write-fails：clear 指令向节点
// 会话写帧失败时响应必须如实报 skipped（reason=node offline），不得报
// pending——报 pending 等于宣称节点会回执，消息实际已被静默丢弃，
// quarantined 资源不再有任何恢复触发点（admin clear 是唯一出口）。
// 与 sess==nil 的 skipped 分支同一语义：连接对象残留但已不可写同样是
// 节点不可达。改坏 dispatchClearWithOp 的 write 失败返回值会红。
func TestDeviceClearReportsSkippedWhenDispatchWriteFails(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	if err := reportDeviceStatus(h.g, "mac1", proto.DeviceOnline, "test status"); err != nil {
		t.Fatal(err)
	}
	if err := h.g.setResourceState("mac1", "browser:webbridge:work", lease.StateQuarantined); err != nil {
		t.Fatal(err)
	}
	// 会话仍在注册表（设备状态 online）但连接已断：write 必失败，且无
	// readLoop/dropConn 清理会话与在飞登记——模拟残留的坏死会话。
	node := dialFakeNode(t, h, "mac1", token, map[string]string{"browser:webbridge:work": "webbridge"})
	_ = node.conn.Close(websocket.StatusGoingAway, "test")
	// 等真实连接的 readLoop 退出（dropConn 标 offline），再重建现场：
	// 设备状态 online + 一个写必失败的残留会话。
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	h.g.mu.Lock()
	h.g.conns["mac1"] = &wsSession{device: "mac1", conn: node.conn}
	h.g.mu.Unlock()
	if err := reportDeviceStatus(h.g, "mac1", proto.DeviceOnline, "rebuild"); err != nil {
		t.Fatal(err)
	}

	raw := h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
	var out struct {
		Cleared []map[string]any `json:"cleared"`
		Pending []map[string]any `json:"pending"`
		Skipped []map[string]any `json:"skipped"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if len(out.Pending) != 0 || len(out.Cleared) != 0 {
		t.Fatalf("unreachable node must not be reported pending/cleared, got %s", raw)
	}
	if len(out.Skipped) != 1 || out.Skipped[0]["device"] != "mac1" || out.Skipped[0]["reason"] != "node offline" {
		t.Fatalf("unreachable node must be skipped with reason=node offline, got %s", raw)
	}
	assertResourceState(t, h, "mac1", "browser:webbridge:work", lease.StateQuarantined)
	// 在飞登记必须已撤销：残留会把后续重验/clear 永久挡在 inflight 判定外。
	h.g.mu.Lock()
	_, busy := h.g.reclaimInFlight["mac1"].resources["browser:webbridge:work"]
	h.g.mu.Unlock()
	if busy {
		t.Fatal("in-flight registration left behind after failed clear dispatch")
	}
}

func TestDeviceClearRemovesQuarantineFromStatus(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	if err := h.g.writeQuarantined("mac1", "echo", quarantineReclaimFailed, "lse_x", "cleanup failed", false); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row := statusResourceJSON(t, raw, "mac1", "echo")
	if row["state"] != lease.StateQuarantined || row["reason"] != quarantineReclaimFailed {
		t.Fatalf("before clear row=%v body=%s", row, raw)
	}
	h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
	waitResourceClean(t, h, "mac1", "echo")
	raw = h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	devices, _ := out["devices"].([]any)
	for _, d := range devices {
		dm, _ := d.(map[string]any)
		if dm["name"] != "mac1" {
			continue
		}
		for _, r := range dm["resources"].([]any) {
			rm, _ := r.(map[string]any)
			if rm["resource"] == "echo" && rm["state"] != lease.StateAvailable {
				t.Fatalf("cleared echo is not available: %s", raw)
			}
		}
	}
}
