package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRevalidateSkipsResourceWithPendingReclaimLease(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "desktop:agent-desktop")
	a := h.createAgent(t, "mac1:desktop:agent-desktop")
	leaseID := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resource": "desktop:agent-desktop",
	}, http.StatusOK))
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ?, reclaim_pending_at = ?, reclaim_reason = ? WHERE id = ?`,
		h.g.clock.Now().Unix(), h.g.clock.Now().Unix(), proto.ReclaimRestart, leaseRawID(leaseID)); err != nil {
		t.Fatal(err)
	}
	if err := h.g.setResourceState("mac1", "desktop:agent-desktop", lease.StateDraining); err != nil {
		t.Fatal(err)
	}

	writeEntered := make(chan struct{}, 1)
	writeReleased := make(chan struct{})
	close(writeReleased)
	h.g.mu.Lock()
	h.g.conns["mac1"] = &wsSession{
		device:       "mac1",
		writeEntered: writeEntered,
		blockWrite:   writeReleased,
	}
	h.g.mu.Unlock()

	h.g.revalidateDraining("mac1")
	select {
	case <-writeEntered:
		t.Fatal("automatic revalidation dispatched a resource with a pending reclaim lease")
	default:
	}
}

func TestReclaimOKFailedResourcesLogsFailure(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "browser:ego:work#1")
	a := h.createAgent(t, "mac1:browser:ego:work#1")
	leaseID := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resource": "browser:ego:work#1",
	}, http.StatusOK))
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ?, reclaim_pending_at = ?, reclaim_reason = ? WHERE id = ?`,
		h.g.clock.Now().Unix(), h.g.clock.Now().Unix(), proto.ReclaimRelease, leaseRawID(leaseID)); err != nil {
		t.Fatal(err)
	}
	seedReclaimID(t, h, "mac1", "rcl_fail_log", "browser:ego:work#1")
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	failErr := "TOOL_UNAVAILABLE: ego task space cleanup failed: Error: task space aru-L1 still exists"
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"browser:ego:work#1"},
		FailedResources: []string{"browser:ego:work#1"},
		Status:          proto.ReclaimOK, ReclaimID: "rcl_fail_log", Error: failErr,
	})
	got := buf.String()
	if !strings.Contains(got, "reclaim failed resource=browser:ego:work#1") {
		t.Fatalf("log=%q want failed resource name", got)
	}
	if !strings.Contains(got, "task space aru-L1 still exists") {
		t.Fatalf("log=%q want cleanup error", got)
	}
	if strings.Contains(got, "reclaim ok reason="+proto.ReclaimRelease+"\n") {
		t.Fatalf("log=%q still ends at reclaim ok without failed resources", got)
	}
	assertResourceQuarantined(t, h, "mac1", "browser:ego:work#1")
}

func TestReclaimClearAndRevalidateHonorFailedResources(t *testing.T) {
	cases := []struct {
		name        string
		op          string
		initial     string
		wantDesktop string
	}{
		{name: "clear", op: "clear", initial: lease.StateQuarantined, wantDesktop: lease.StateQuarantined},
		{name: "revalidate", op: proto.ReclaimRevalidate, initial: lease.StateDraining, wantDesktop: lease.StateQuarantined},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			h.addDevice(t, "mac1")
			for _, resource := range []string{"desktop:agent-desktop", "browser:webbridge:work"} {
				if err := h.g.setResourceState("mac1", resource, tc.initial); err != nil {
					t.Fatal(err)
				}
			}

			seedReclaimID(t, h, "mac1", "rcl_fail", "desktop:agent-desktop", "browser:webbridge:work")
			h.g.applyReclaimResult(proto.WSMessage{
				Type: proto.WSReclaimResult, Op: tc.op, Device: "mac1",
				Resources: []string{"desktop:agent-desktop", "browser:webbridge:work"}, FailedResources: []string{"desktop:agent-desktop"},
				Status: proto.ReclaimOK, ReclaimID: "rcl_fail",
			})

			for resource, want := range map[string]string{
				"desktop:agent-desktop": tc.wantDesktop, "browser:webbridge:work": lease.StateAvailable,
			} {
				var got string
				err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, "mac1", resource).Scan(&got)
				if err == sql.ErrNoRows {
					got = lease.StateAvailable
				} else if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Errorf("%s result resource %s state=%q want %q", tc.op, resource, got, want)
				}
				if resource == "desktop:agent-desktop" && want == lease.StateQuarantined {
					var reason string
					if err := h.g.db.QueryRow(`SELECT reason FROM resource_states WHERE device = ? AND resource = ?`, "mac1", resource).Scan(&reason); err != nil {
						t.Fatal(err)
					}
					if reason != quarantineReclaimFailed {
						t.Errorf("%s desktop reason=%q want %q", tc.op, reason, quarantineReclaimFailed)
					}
				}
			}
		})
	}
}

func TestRevalidateResultCannotClearQuarantine(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeToken}}
	conn, _, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(h.url, "http://")+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_quarantine",
		ResourceAdapters: map[string]string{"desktop:agent-desktop": "desktop"},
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

	a := h.createAgent(t, "mac1:desktop:agent-desktop")
	leaseID := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resource": "desktop:agent-desktop",
	}, http.StatusOK))
	// 消费实际推送的 grant，之后读取的字节就是网关发出的重验请求。
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.g.setResourceState("mac1", "desktop:agent-desktop", lease.StateDraining); err != nil {
		t.Fatal(err)
	}
	assertQuarantined := func() {
		t.Helper()
		var state string
		err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, "mac1", "desktop:agent-desktop").Scan(&state)
		if err == sql.ErrNoRows {
			state = lease.StateAvailable
		} else if err != nil {
			t.Fatal(err)
		}
		if state != lease.StateQuarantined {
			t.Fatalf("resource state=%q want=%q", state, lease.StateQuarantined)
		}
	}
	h.g.revalidateDraining("mac1")
	_, payload, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var request proto.WSMessage
	if err := json.Unmarshal(payload, &request); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ?, reclaim_pending_at = ?, reclaim_reason = ? WHERE id = ?`,
		h.g.clock.Now().Unix(), h.g.clock.Now().Unix(), proto.ReclaimRestart, leaseRawID(leaseID)); err != nil {
		t.Fatal(err)
	}
	h.g.unregisterReclaimInFlightByID("mac1", request.ReclaimID)
	seedReclaimID(t, h, "mac1", "rcl_restart", "desktop:agent-desktop")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRestart, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"desktop:agent-desktop"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_restart",
	})
	assertQuarantined()

	// 先发出的重验结果晚到，身份已不是当前操作，不得覆盖回收结果建立的隔离。
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRevalidate, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"desktop:agent-desktop"}, Status: proto.ReclaimOK,
		ReclaimID: request.ReclaimID,
	})
	assertQuarantined()

	// 只有当前操作的人工 clear 结果才能解除隔离。
	seedReclaimID(t, h, "mac1", "rcl_clear", "desktop:agent-desktop")
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: "clear", LeaseID: leaseRawID(leaseID),
		Device: "mac1", Resources: []string{"desktop:agent-desktop"}, Status: proto.ReclaimOK,
		ReclaimID: "rcl_clear",
	})
	waitResourceClean(t, h, "mac1", "desktop:agent-desktop")

	if request.Type != proto.WSReclaimClear || request.Op != proto.ReclaimRevalidate || len(request.Resources) != 1 || request.Resources[0] != "desktop:agent-desktop" {
		t.Fatalf("wire revalidation request=%s, want reclaim_clear op=revalidate resources=[desktop]", payload)
	}
	if !strings.Contains(string(payload), `"op":"`+proto.ReclaimRevalidate+`"`) {
		t.Fatalf("actual WebSocket payload omitted revalidate operation: %s", payload)
	}
}
