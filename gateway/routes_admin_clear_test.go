package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// device-clear-reports-cleared-before-node-result：admin device clear 在节点
// 结果未定时不得回报 cleared——节点重跑清理与健康检查是异步的，结果未回前
// 只能报 pending；节点结果失败时资源仍隔离（reclaim_result quarantined）。
// 改坏 routes_admin.go 的回报时机会红。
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
