package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func requirePolicyClose(t *testing.T, conn *websocket.Conn, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation || !strings.Contains(err.Error(), want) {
		t.Fatalf("frame=%s error=%v, want policy violation mentioning %q", data, err, want)
	}
}

func TestV6RejectsUnsequencedReadiness(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"hello", proto.WSDeviceStatus} {
		t.Run(stage, func(t *testing.T) {
			h := startGateway(t)
			token := h.addDevice(t, "mac1")
			const readiness = `,"resource_readiness":[{"resource":"echo","ready":false,"seq":-1,"reason":"must not persist"}]}`
			if stage == "hello" {
				hello := strings.TrimSuffix(string(encodeReconcileHello("boot")), "}") + readiness
				peer := dialReconcilePeer(t, h, token, []byte(hello))
				requirePolicyClose(t, peer.conn, "hello resource_readiness")
				assertDeviceStatus(t, h.g, "mac1", proto.DeviceOffline)
			} else {
				peer := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo"})
				if err := peer.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"device_status","status":"online"`+readiness)); err != nil {
					t.Fatal(err)
				}
				requirePolicyClose(t, peer.conn, "device_status")
			}
			var n int
			if err := h.g.db.QueryRow(`SELECT count(*) FROM resource_readiness WHERE device = 'mac1'`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("invalid readiness persisted: rows=%d error=%v", n, err)
			}
		})
	}
}

func TestV6RejectsMalformedReclaimVerdicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, verdicts string }{
		{"missing verdicts", ``},
		{"empty verdicts", `,"resource_verdicts":[]`},
		{"missing actor", `,"resource_verdicts":[{"resource":"browser:webbridge:work","clean":"proven","ready":true,"seq":1}]`},
		{"null actor", `,"resource_verdicts":[{"resource":"browser:webbridge:work","clean":"proven","ready":true,"seq":1,"actor_possible":null}]`},
		{"zero sequence", `,"resource_verdicts":[{"resource":"browser:webbridge:work","clean":"proven","ready":true,"seq":0,"actor_possible":false}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			token := h.addDevice(t, "mac1")
			_, id, peer := setupReleaseInFlight(t, h, token)
			frame := `{"type":"reclaim_result","op":"release","device":"mac1","lease_id":"` + leaseRawID(id) + `","reclaim_id":"` + peer.reclaimID + `","status":"ok","resources":["browser:webbridge:work"]` + tc.verdicts + `}`
			if err := peer.conn.Write(t.Context(), websocket.MessageText, []byte(frame)); err != nil {
				t.Fatal(err)
			}
			want := "reclaim_result"
			if tc.name == "missing actor" || tc.name == "null actor" {
				want = "invalid websocket frame"
			}
			requirePolicyClose(t, peer.conn, want)
			assertResourceState(t, h, "mac1", "browser:webbridge:work", lease.StateDraining)
		})
	}
}
