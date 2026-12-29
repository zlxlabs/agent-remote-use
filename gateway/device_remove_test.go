package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeviceRemoveDetachesBeforeBlockingClose(t *testing.T) {
	t.Parallel()
	t.Run("different token session remains attached", func(t *testing.T) {
		h := startGateway(t)
		token := h.addDevice(t, "different-token")
		node := dialFakeNode(t, h, "different-token", token, map[string]string{"echo": "echo"})
		defer node.conn.CloseNow()
		h.g.mu.Lock()
		original := h.g.conns["different-token"]
		h.g.mu.Unlock()
		_, replacement, err := newToken(proto.KindNode, "", "different-token")
		if err != nil {
			t.Fatal(err)
		}
		if err := h.g.insertToken(replacement); err != nil {
			t.Fatal(err)
		}
		if _, err := h.g.db.Exec(`UPDATE devices SET node_token_id = ? WHERE name = ?`, replacement.id, "different-token"); err != nil {
			t.Fatal(err)
		}
		if err := h.g.removeDevice("different-token", ""); err != nil {
			t.Fatal(err)
		}
		h.g.mu.Lock()
		current := h.g.conns["different-token"]
		h.g.mu.Unlock()
		if current != original {
			t.Fatal("removal detached a session with a different token")
		}
	})
	t.Run("failed commit retains session and state", func(t *testing.T) {
		h := startGateway(t)
		token := h.addDevice(t, "commit-device")
		node := dialFakeNode(t, h, "commit-device", token, map[string]string{"echo": "echo"})
		defer node.conn.CloseNow()
		h.g.mu.Lock()
		original := h.g.conns["commit-device"]
		h.g.mu.Unlock()
		_, err := h.g.db.Exec(`CREATE TABLE remove_test_parent (id INTEGER PRIMARY KEY);
			CREATE TABLE remove_test_child (parent INTEGER REFERENCES remove_test_parent(id) DEFERRABLE INITIALLY DEFERRED);
			CREATE TRIGGER remove_test_commit_failure AFTER DELETE ON devices BEGIN
				INSERT INTO remove_test_child(parent) VALUES (1);
			END;`)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.g.removeDevice("commit-device", ""); err == nil {
			t.Fatal("expected deferred constraint failure at commit")
		}
		if _, err := h.g.lookupToken(token); err != nil {
			t.Fatalf("token changed on failed commit: %v", err)
		}
		if _, err := h.g.getDevice("commit-device"); err != nil {
			t.Fatalf("device changed on failed commit: %v", err)
		}
		h.g.mu.Lock()
		sess, adapter := h.g.conns["commit-device"], h.g.resourceAdapters["commit-device"]["echo"]
		h.g.mu.Unlock()
		if sess != original || adapter != "echo" {
			t.Fatalf("failed commit changed session or resource: same=%t adapter=%s", sess == original, adapter)
		}
	})
	for _, leave := range []bool{false, true} {
		t.Run(fmt.Sprintf("leave=%t", leave), func(t *testing.T) {
			h := startGateway(t)
			oldToken := h.addDevice(t, "remove-old")
			h.addDevice(t, "remove-other")
			old := dialFakeNode(t, h, "remove-old", oldToken, map[string]string{"echo": "echo"})
			defer old.conn.CloseNow()
			for _, name := range []string{"remove-old", "remove-other"} {
				if err := h.g.writeToolUnavailable(name, "echo", "probe failed"); err != nil {
					t.Fatal(err)
				}
			}

			path, token, body := "/v1/admin/devices/remove", h.admin, `{"name":"remove-old"}`
			if leave {
				path, token, body = "/v1/node/leave", oldToken, `{}`
			}
			result := make(chan error, 1)
			go func() {
				req, err := http.NewRequest(http.MethodPost, h.url+path, strings.NewReader(body))
				if err != nil {
					result <- err
					return
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					result <- err
					return
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err == nil && (resp.StatusCode != http.StatusOK || !bytes.Contains(data, []byte(`"removed":"remove-old"`))) {
					err = fmt.Errorf("remove response status=%d body=%s", resp.StatusCode, data)
				}
				result <- err
			}()

			// 读到已提交的删除是同步点；旧客户端此时不读关闭帧。
			deadline := time.Now().Add(2 * time.Second)
			for {
				var count int
				if err := h.g.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE name = ?`, "remove-old").Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("device removal was not committed")
				}
				runtime.Gosched()
			}
			var removed, remaining int
			if err := h.g.db.QueryRow(`SELECT count(*) FILTER (WHERE device = 'remove-old'), count(*) FILTER (WHERE device = 'remove-other')
				FROM resource_readiness`).Scan(&removed, &remaining); err != nil || removed != 0 || remaining != 1 {
				t.Fatalf("device removal changed wrong readiness rows: removed=%d retained=%d err=%v", removed, remaining, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url+"/v1/admin/devices/remove", strings.NewReader(`{"name":"remove-other"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+h.admin)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("other device blocked while old close waited: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("other device removal status=%d", resp.StatusCode)
			}
			select {
			case err := <-result:
				t.Fatalf("remove returned before close handshake: %v", err)
			default:
			}

			newToken := h.addDevice(t, "remove-old")
			current := dialFakeNode(t, h, "remove-old", newToken, map[string]string{"echo": "echo"})
			closed := watchConnClose(t, old.conn)
			waitConnClosed(t, closed)
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("remove did not return after close handshake")
			}
			h.g.mu.Lock()
			sess := h.g.conns["remove-old"]
			adapter := h.g.resourceAdapters["remove-old"]["echo"]
			h.g.mu.Unlock()
			if sess == nil || sess.conn == nil || adapter != "echo" {
				t.Fatalf("new session or resources lost: session=%v adapter=%s", sess != nil, adapter)
			}
			dev, err := h.g.getDevice("remove-old")
			if err != nil || dev.Status != proto.DeviceOnline {
				t.Fatalf("new device status=%v err=%v", dev, err)
			}
			_ = current.conn.Close(websocket.StatusNormalClosure, "")
		})
	}
}

func TestNodeLeaveRemovesDeviceAndAllAgentGrantsOverHTTP(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeToken := h.addDevice(t, "leave-device")
	agent := h.createAgent(t, "leave-device:echo", "leave-device:desktop:agent-desktop")
	h.do(t, agent, http.MethodPost, "/v1/node/leave", map[string]string{}, http.StatusUnauthorized)
	h.do(t, nodeToken, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "leave-device"}, http.StatusUnauthorized)
	nodeID, err := h.g.lookupToken(nodeToken)
	if err != nil {
		t.Fatal(err)
	}

	h.do(t, nodeToken, http.MethodPost, "/v1/node/leave", map[string]string{}, http.StatusOK)
	if _, err := h.g.getDevice("leave-device"); !proto.Is(err, proto.NO_MATCH) {
		t.Fatalf("removed device lookup err=%v", err)
	}
	var revoked sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT revoked_at FROM tokens WHERE id = ?`, nodeID.tokenID).Scan(&revoked); err != nil || !revoked.Valid {
		t.Fatalf("node token revoked=%v err=%v", revoked, err)
	}
	var grants int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM token_resources WHERE device = ?`, "leave-device").Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("remaining grants=%d err=%v", grants, err)
	}
	status := h.do(t, agent, http.MethodGet, "/v1/status", nil, http.StatusOK)
	var statusBody struct {
		Devices []map[string]any `json:"devices"`
	}
	if err := json.Unmarshal(status, &statusBody); err != nil {
		t.Fatal(err)
	}
	if len(statusBody.Devices) != 0 {
		t.Fatalf("removed device remains in status: %s", status)
	}
	if _, err := h.g.lookupToken(nodeToken); !proto.Is(err, proto.UNAUTHORIZED) {
		t.Fatalf("old node token lookup err=%v", err)
	}
	// 同名设备可重新注册，旧授权不随设备名复活。
	newNodeToken := h.addDevice(t, "leave-device")
	if newNodeToken == nodeToken {
		t.Fatal("rejoined device reused its old node token")
	}
	if _, err := h.g.lookupToken(newNodeToken); err != nil {
		t.Fatalf("new node token rejected: %v", err)
	}
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM token_resources WHERE token_id = ? AND device = ?`, nodeID.tokenID, "leave-device").Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("old grants revived=%d err=%v", grants, err)
	}
}

func TestDeviceRemoveRejectsActiveLeaseWithoutPartialChanges(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeToken := h.addDevice(t, "held-device")
	agent := h.createAgent(t, "held-device:echo")
	nodeID, err := h.g.lookupToken(nodeToken)
	if err != nil {
		t.Fatal(err)
	}
	agentID, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	now := h.g.clock.Now().Unix()
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at, holder_label)
		VALUES ('leave-held-lease', 'held-device', ?, 60, ?, ?, 'visible-holder')`, agentID.tokenID, now, now+60); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO lease_resources(lease_id, device, resource) VALUES ('leave-held-lease', 'held-device', 'echo')`); err != nil {
		t.Fatal(err)
	}
	body := h.do(t, nodeToken, http.MethodPost, "/v1/node/leave", map[string]string{}, http.StatusConflict)
	if !strings.Contains(string(body), "visible-holder") {
		t.Fatalf("conflict did not identify holder: %s", body)
	}
	if _, err := h.g.getDevice("held-device"); err != nil {
		t.Fatalf("device removed despite active lease: %v", err)
	}
	var revoked sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT revoked_at FROM tokens WHERE id = ?`, nodeID.tokenID).Scan(&revoked); err != nil || revoked.Valid {
		t.Fatalf("node token partially revoked=%v err=%v", revoked, err)
	}
	var grants int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM token_resources WHERE device = ?`, "held-device").Scan(&grants); err != nil || grants != 1 {
		t.Fatalf("grants changed despite conflict=%d err=%v", grants, err)
	}
}

func TestDeviceRemoveSettlesOnlyItsUnfinishedCalls(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	token, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ id, device, status, want string }{
		{"c_running", "mac1", proto.CallRunning, proto.LOST},
		{"c_unknown", "mac1", proto.CallUnknown, proto.LOST},
		{"c_succeeded", "mac1", proto.CallSucceeded, proto.CallSucceeded},
		{"c_other_device", "mac2", proto.CallRunning, proto.CallRunning},
	}
	for _, tc := range cases {
		if err := h.g.insertCall(callRow{TokenID: token.tokenID, CallID: tc.id, DispatchID: "d_" + tc.id,
			LeaseID: "L1", Device: tc.device, Resource: "echo", Tool: "echo", Params: "{}", Status: tc.status,
		}); err != nil {
			t.Fatal(err)
		}
	}
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "mac1"}, http.StatusOK)
	for _, tc := range cases {
		callStatusIs(t, h, h.admin, tc.id, tc.want)
	}
}

func TestAdminDeviceRemoveUsesSameRemovalPath(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeToken := h.addDevice(t, "admin-remove")
	h.createAgent(t, "admin-remove:echo")
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "admin-remove"}, http.StatusOK)
	if _, err := h.g.getDevice("admin-remove"); !proto.Is(err, proto.NO_MATCH) {
		t.Fatalf("admin remove did not remove device: %v", err)
	}
	if _, err := h.g.lookupToken(nodeToken); !proto.Is(err, proto.UNAUTHORIZED) {
		t.Fatalf("admin remove did not revoke node token: %v", err)
	}
}
