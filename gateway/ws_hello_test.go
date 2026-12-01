package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestReplacementHelloErrorLeavesOldSessionAndStateIntact(t *testing.T) {
	for _, stage := range []string{"pending readiness query", "call reconciliation"} {
		t.Run(stage, func(t *testing.T) {
			h := startGateway(t)
			token := h.addDevice(t, "mac1")
			old, _ := dialReadinessBoot(t, h, token, proto.WSMessage{
				Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "old-boot",
				InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo", "exec": "exec"},
				ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Seq: 10, Reason: "old boot failure"}},
			})
			agent := h.createAgent(t, "mac1:echo", "mac1:exec")
			id := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "exec"}, http.StatusOK))
			seedUploadCall(t, h, leaseRawID(id), "exec", "c_hello", "d_hello")

			hello := proto.WSMessage{
				Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "replacement-boot",
				InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"exec": "exec"},
			}
			execSQL := func(query string) {
				t.Helper()
				if _, err := h.g.db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "pending readiness query" {
				// Reset can still delete a row, but the later SELECT resource fails.
				execSQL(`ALTER TABLE resource_states RENAME COLUMN resource TO resource_hidden`)
			} else {
				hello.ResourceReadiness = []proto.ResourceReadiness{{Resource: "exec", Seq: 100, Reason: "new boot failure"}}
				execSQL(`CREATE TRIGGER fail_hello_calls BEFORE UPDATE OF status ON calls
					WHEN OLD.dispatch_id = 'd_hello' BEGIN SELECT RAISE(ABORT, 'test call reconciliation failure'); END`)
			}
			requireHelloInternalClose(t, h, token, hello)
			if stage == "pending readiness query" {
				execSQL(`ALTER TABLE resource_states RENAME COLUMN resource_hidden TO resource`)
			}
			if state, reason, detail := readResourceRow(t, h, "mac1", "echo"); state != lease.StateToolUnavail || reason != "old boot failure" || detail != bootReadinessDetail {
				t.Fatalf("old boot row changed on failed hello: %s / %s / %s", state, reason, detail)
			}
			if state, _, _ := readResourceRow(t, h, "mac1", "exec"); state != lease.StateAvailable {
				t.Fatalf("new hello left exec in state %s", state)
			}
			var boot, status string
			if err := h.g.db.QueryRow(`SELECT boot_id, status FROM devices WHERE name = 'mac1'`).Scan(&boot, &status); err != nil || boot != "old-boot" || status != proto.DeviceOnline {
				t.Fatalf("failed hello published device boot=%s status=%s err=%v", boot, status, err)
			}
			l, err := h.g.getLease(leaseRawID(id))
			if err != nil || l.ReleasedAt != nil || l.ReclaimPendingAt != nil {
				t.Fatalf("failed hello released the old lease: %+v err=%v", l, err)
			}
			if err := h.g.db.QueryRow(`SELECT status FROM calls WHERE dispatch_id = 'd_hello'`).Scan(&status); err != nil || status != proto.CallRunning {
				t.Fatalf("failed hello changed old call to %s err=%v", status, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for _, seq := range []int64{5, 11} {
				old.send(t, proto.WSMessage{
					Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, BootID: "old-boot",
					ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: seq}},
				})
				if err := old.conn.Ping(ctx); err != nil {
					t.Fatal(err)
				}
				if seq == 5 {
					assertResourceState(t, h, "mac1", "echo", lease.StateToolUnavail)
				}
			}
			if state, _, _ := readResourceRow(t, h, "mac1", "echo"); state != lease.StateAvailable {
				t.Fatalf("old session proof did not restore echo: %s", state)
			}
			// The old declaration must still allow echo through the HTTP grant path.
			leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
		})
	}
}

func TestFailedHelloDoesNotConsumeApprovedPairing(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "session", "mac1", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(id, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, token, _, err := h.g.collectPairing(id, "session")
	if err != nil {
		t.Fatal(err)
	}
	hello := proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "first-boot",
		InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo"},
	}
	if _, err := h.g.db.Exec(`ALTER TABLE resource_states RENAME COLUMN resource TO resource_hidden`); err != nil {
		t.Fatal(err)
	}
	requireHelloInternalClose(t, h, token, hello)
	if state, err := h.g.pairingState(id); err != nil || state != pairingApproved {
		t.Fatalf("failed hello changed pairing to %q err=%v, want approved", state, err)
	}
	if _, err := h.g.db.Exec(`ALTER TABLE resource_states RENAME COLUMN resource_hidden TO resource`); err != nil {
		t.Fatal(err)
	}
	dialReadinessBoot(t, h, token, hello)
	if state, err := h.g.pairingState(id); err != nil || state != pairingConsumed {
		t.Fatalf("successful hello pairing=%q err=%v, want consumed", state, err)
	}
}

func requireHelloInternalClose(t *testing.T, h *harness, token string, hello proto.WSMessage) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(h.url, "http://")+"/v1/node/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	(&fakeNodeConn{conn: conn}).send(t, hello)
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("hello got %v, want 1011", err)
	}
}
