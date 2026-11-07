package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// device-clear-reports-cleared-before-node-result：admin device clear 在节点
// 结果未定时不得回报 cleared——节点重跑清理与健康检查是异步的，结果未回前
// 只能报 pending；节点结果失败时资源仍隔离（reclaim_result quarantined）。
// 改坏 routes_admin.go 的回报时机会红。
func TestDeviceClearReportsDesktopOnlyDeferredResources(t *testing.T) {
	cases := []struct {
		name                 string
		status               string
		desktopOnly          bool
		resources            []string
		connected            bool
		wantPending          bool
		wantPendingResources []string
		wantSkippedReason    string
		wantSkippedResources []string
	}{
		{name: "desktop only", status: proto.DeviceToolUnavailable, desktopOnly: true, resources: []string{"desktop"}, wantSkippedReason: "device tool_unavailable", wantSkippedResources: []string{"desktop"}},
		{name: "desktop and browser", status: proto.DeviceToolUnavailable, desktopOnly: true, resources: []string{"desktop", "browser:work"}, connected: true, wantPending: true, wantPendingResources: []string{"browser:work"}, wantSkippedReason: "device tool_unavailable", wantSkippedResources: []string{"desktop"}},
		{name: "offline keeps existing response", status: proto.DeviceOffline, resources: []string{"desktop"}, wantSkippedReason: "offline"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			h.addDevice(t, "mac1")
			if err := h.g.applyDeviceStatus("mac1", tc.status, "test status", tc.desktopOnly); err != nil {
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
				h.g.mu.Lock()
				h.g.conns["mac1"] = &wsSession{device: "mac1", writeEntered: make(chan struct{}, 1), blockWrite: writeReleased}
				h.g.mu.Unlock()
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
			if len(out.Skipped) != 1 || out.Skipped[0].Device != "mac1" || out.Skipped[0].Reason != tc.wantSkippedReason || !slices.Equal(out.Skipped[0].Resources, tc.wantSkippedResources) {
				t.Fatalf("skipped=%+v, want reason=%q resources=%v; response=%s", out.Skipped, tc.wantSkippedReason, tc.wantSkippedResources, raw)
			}
		})
	}
}

func TestDeviceClearReportsPendingBeforeNodeResult(t *testing.T) {
	h := startGateway(t)
	stopNode := startNode(t, h, "mac1")
	defer stopNode()
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', 'desktop', 'quarantined', 0)`); err != nil {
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
