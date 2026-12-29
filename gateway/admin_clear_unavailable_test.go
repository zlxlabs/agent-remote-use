package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestAdminDeviceClearReportsOnlyDeletedUnavailableRows(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	h.addDevice(t, "mac2")
	quarantined := "browser:webbridge:work"
	old := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo", "exec": "exec", quarantined: "webbridge"})
	// A legacy persistent fault and a boot fault on the same resource clear once.
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device,resource,state,reason,since,lease_id,detail,updated_at)
		VALUES ('mac1','echo','tool_unavailable','screen locked',1,'','',1),
		       ('mac2','echo','tool_unavailable','screen locked',1,'','',1)`); err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"echo", "exec", quarantined} {
		if err := h.g.writeToolUnavailable("mac1", resource, "startup failed"); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.g.setResourceState("mac1", quarantined, lease.StateQuarantined); err != nil {
		t.Fatal(err)
	}
	agent := h.createAgent(t, "mac1:echo")
	request := map[string]any{"device": "mac1", "resource": "echo", "holder": "t"}
	if raw := acquireBody(t, h, agent, request, http.StatusServiceUnavailable); errCode(t, raw) != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("legacy row did not block lease: %s", raw)
	}
	clear := map[string]string{"name": "mac1"}
	const endpoint = "/v1/admin/devices/clear"
	h.do(t, agent, "POST", endpoint, clear, http.StatusUnauthorized)
	assertResourceState(t, h, "mac1", "echo", lease.StateToolUnavail)
	raw := h.do(t, h.admin, "POST", endpoint, clear, http.StatusOK)
	var out struct {
		Cleared []struct {
			Device    string   `json:"device"`
			Resources []string `json:"resources"`
		} `json:"cleared"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Cleared) != 1 || out.Cleared[0].Device != "mac1" || !slices.Equal(out.Cleared[0].Resources, []string{"echo", "exec"}) {
		t.Fatalf("clear response=%s, want only deleted echo and exec in cleared", raw)
	}
	if msg := old.readFrame(t, "quarantine clear"); msg.Type != proto.WSReclaimClear || !slices.Equal(msg.Resources, []string{quarantined}) {
		t.Fatalf("clear frame=%+v, want only quarantined browser sent for verification", msg)
	}
	for _, resource := range []string{"echo", "exec"} {
		var count int
		if err := h.g.db.QueryRow(`SELECT count(*) FROM (`+projectedResourceStates+`) WHERE device = 'mac1' AND resource = ?`, resource).Scan(&count); err != nil || count != 0 {
			t.Fatalf("rows for %s after clear: count=%d err=%v", resource, count, err)
		}
	}
	assertResourceState(t, h, "mac1", quarantined, lease.StateQuarantined)
	assertResourceState(t, h, "mac2", "echo", lease.StateToolUnavail)
	// 第二次申请用新 body（第一次已注入前置句柄字段，复用会撞 lease_id）。
	leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo", "holder": "t"}, http.StatusOK))
	raw = h.do(t, h.admin, "POST", endpoint, clear, http.StatusOK)
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Cleared) != 0 {
		t.Fatalf("second clear reported removals: %s err=%v", raw, err)
	}
}
