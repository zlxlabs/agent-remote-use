package gateway

import (
	"encoding/json"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func countDeviceNodeTokens(t *testing.T, g *Gateway, device string) int {
	t.Helper()
	var n int
	if err := g.db.QueryRow(`SELECT COUNT(1) FROM tokens WHERE kind = ? AND device = ?`, proto.KindNode, device).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func grantPairs(t *testing.T, g *Gateway, tokenID string) []string {
	t.Helper()
	rows, err := g.db.Query(`SELECT device || ':' || resource FROM token_resources WHERE token_id = ? ORDER BY device, resource`, tokenID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDeviceRetokenRotatesLiveToken(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	oldTok := h.addDevice(t, "mac1")
	oldIdent, err := h.g.lookupToken(oldTok)
	if err != nil {
		t.Fatal(err)
	}
	n := dialFakeNode(t, h, "mac1", oldTok, map[string]string{"echo": "echo"})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	closed := watchConnClose(t, n.conn)
	agent := h.createAgent(t, "mac1:echo")
	agentIdent, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	beforeGrants := grantPairs(t, h.g, agentIdent.tokenID)
	if len(beforeGrants) != 1 || beforeGrants[0] != "mac1:echo" {
		t.Fatalf("agent grants before retoken=%v", beforeGrants)
	}

	raw, err := runAdminOp(t, h, "admin device retoken", map[string]string{"name": "mac1"})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Name  string `json:"name"`
		Token string `json:"token"`
		ID    string `json:"id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if out.Name != "mac1" || out.Token == "" || out.Token == oldTok || out.ID == oldIdent.tokenID {
		t.Fatalf("retoken response=%+v old_token_id=%s", out, oldIdent.tokenID)
	}
	waitConnClosed(t, closed)
	assertNodeWSUnauthorized(t, h, oldTok)

	dev, err := h.g.getDevice("mac1")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Name != "mac1" || dev.NodeTokenID != out.ID {
		t.Fatalf("device after retoken name=%s node_token_id=%s want mac1/%s", dev.Name, dev.NodeTokenID, out.ID)
	}
	afterGrants := grantPairs(t, h.g, agentIdent.tokenID)
	if len(afterGrants) != 1 || afterGrants[0] != "mac1:echo" {
		t.Fatalf("agent grants changed after retoken: %v", afterGrants)
	}

	_ = dialFakeNode(t, h, "mac1", out.Token, map[string]string{"echo": "echo"})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
}

func TestDeviceRetokenMissingDeviceLeavesNoToken(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	before := countDeviceNodeTokens(t, h.g, "ghost")
	_, err := runAdminOp(t, h, "admin device retoken", map[string]string{"name": "ghost"})
	if !proto.Is(err, proto.NOT_FOUND) {
		t.Fatalf("missing device retoken err=%v want NOT_FOUND", err)
	}
	if got := countDeviceNodeTokens(t, h.g, "ghost"); got != before {
		t.Fatalf("missing device retoken left %d node tokens, before=%d", got, before)
	}
}
