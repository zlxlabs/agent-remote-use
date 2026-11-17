package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const inflightQuarantineDetail = "inflight: inflight calls did not return during reclaim"

type e2eHealInvoker struct {
	entered  chan struct{}
	release  chan struct{}
	cleanups atomic.Int32
}

func (i *e2eHealInvoker) Invoke(_ string, _ []byte) ([]byte, error) {
	i.entered <- struct{}{}
	<-i.release
	return []byte(`{"message":"finished"}`), nil
}

func (i *e2eHealInvoker) CleanupSession(string, string) error {
	i.cleanups.Add(1)
	return nil
}

func (i *e2eHealInvoker) Decl() proto.AdapterDecl { return echodecl.Declaration }

// E2E：真实网关与 node.Run 通过 WebSocket 完成「在途隔离→调用返回→共用 clear 清理→
// 自愈通知→资源空闲+持久审计」。改坏 node 的自愈 producer、网关 WS 路由或 SQL
// 状态/审计事务任一边界都会红。
func TestE2EInflightReturnSelfHealsThroughGatewayAndNode(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	inv := &e2eHealInvoker{entered: make(chan struct{}, 1), release: make(chan struct{})}
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{
		GatewayURL: h.url, Token: nodeToken, Device: "mac1",
		Adapters:  map[string]node.Invoker{"echo": inv},
		Decls:     []proto.AdapterDecl{echodecl.Declaration},
		Connected: connected, DrainTimeout: 20 * time.Millisecond, AbortGrace: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	nodeDone := make(chan struct{})
	go func() {
		defer close(nodeDone)
		_ = n.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-nodeDone:
		case <-time.After(10 * time.Second):
			t.Error("node.Run did not stop after cancellation")
		}
	})
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not connect to gateway")
	}

	agent := h.createAgent(t, "mac1:echo")
	leaseID := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resource": "echo", "ttl_seconds": 300,
	}, http.StatusOK))
	callDone := make(chan []byte, 1)
	go func() {
		body, _ := json.Marshal(map[string]any{
			"call_id": "c_self_heal_e2e", "lease_id": leaseID,
			"resource": "echo", "tool": "echo", "params": json.RawMessage(`{"message":"block"}`),
		})
		client := &http.Client{Timeout: 20 * time.Second}
		req, err := http.NewRequest(http.MethodPost, h.url+"/v1/calls", strings.NewReader(string(body)))
		if err != nil {
			callDone <- []byte(err.Error())
			return
		}
		req.Header.Set("Authorization", "Bearer "+agent)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			callDone <- []byte(err.Error())
			return
		}
		defer resp.Body.Close()
		result, err := io.ReadAll(resp.Body)
		if err != nil {
			callDone <- []byte(err.Error())
			return
		}
		callDone <- result
	}()
	select {
	case <-inv.entered:
	case <-time.After(10 * time.Second):
		select {
		case result := <-callDone:
			t.Fatalf("node did not enter upstream call; HTTP result=%s", result)
		default:
			t.Fatal("node did not enter the blocking upstream call")
		}
	}
	h.do(t, agent, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseID}, http.StatusOK)
	waitFor(t, "gateway records the original inflight quarantine", func() bool {
		var state, reason, owner, detail string
		err := h.g.db.QueryRow(`SELECT state, reason, lease_id, detail FROM resource_states WHERE device = ? AND resource = ?`,
			"mac1", "echo").Scan(&state, &reason, &owner, &detail)
		return err == nil && state == lease.StateQuarantined && reason == quarantineReclaimFailed &&
			owner == leaseRawID(leaseID) && detail == inflightQuarantineDetail
	})

	close(inv.release)
	select {
	case result := <-callDone:
		var call struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(result, &call); err != nil || call.Status != proto.CallSucceeded {
			t.Fatalf("released call response=%s decode=%v, want SUCCEEDED", result, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("gateway call did not finish after releasing the upstream")
	}
	waitFor(t, "self-heal clears resource and writes its audit", func() bool {
		var stateCount, auditCount int
		if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM resource_states WHERE device = ? AND resource = ?`, "mac1", "echo").Scan(&stateCount); err != nil {
			return false
		}
		if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM reclaim_self_heal_audit WHERE device = ? AND lease_id = ? AND resource = ?`,
			"mac1", leaseRawID(leaseID), "echo").Scan(&auditCount); err != nil {
			return false
		}
		return stateCount == 0 && auditCount == 1 && inv.cleanups.Load() == 1
	})
	var originalReason string
	var healedAt int64
	if err := h.g.db.QueryRow(`SELECT original_reason, healed_at FROM reclaim_self_heal_audit WHERE device = ? AND lease_id = ? AND resource = ?`,
		"mac1", leaseRawID(leaseID), "echo").Scan(&originalReason, &healedAt); err != nil {
		t.Fatal(err)
	}
	wantReason := quarantineReclaimFailed + ": " + inflightQuarantineDetail
	if originalReason != wantReason || healedAt <= 0 {
		t.Fatalf("audit original_reason=%q healed_at=%d want reason=%q and positive timestamp", originalReason, healedAt, wantReason)
	}
}

// 网关只清除仍由同一 lease 的 reclaim_failed/inflight 证据隔离的资源；不匹配
// lease、隔离状态或隔离原因必须拒绝且不写审计。
func TestApplyReclaimHealRejectsMismatchedQuarantine(t *testing.T) {
	for _, tc := range []struct {
		name       string
		state      string
		reason     string
		leaseID    string
		msgLeaseID string
		detail     string
	}{
		{name: "lease mismatch", state: lease.StateQuarantined, reason: quarantineReclaimFailed,
			leaseID: "L_actual", msgLeaseID: "L_other", detail: inflightQuarantineDetail},
		{name: "not reclaim_failed", state: lease.StateQuarantined, reason: proto.ReclaimRelease,
			leaseID: "L_actual", msgLeaseID: "L_actual", detail: inflightQuarantineDetail},
		{name: "not quarantined", state: lease.StateDraining, reason: "", leaseID: "",
			msgLeaseID: "L_actual", detail: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			h.addDevice(t, "mac1")
			if tc.state == lease.StateQuarantined {
				if err := h.g.writeQuarantined("mac1", "echo", tc.reason, tc.leaseID, tc.detail, false); err != nil {
					t.Fatal(err)
				}
			} else if err := h.g.setResourceState("mac1", "echo", tc.state); err != nil {
				t.Fatal(err)
			}
			h.g.applyReclaimHeal("mac1", proto.WSMessage{
				Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: tc.msgLeaseID,
				Resources: []string{"echo"}, OriginalReason: inflightQuarantineDetail,
			})
			var state, reason, owner, detail string
			if err := h.g.db.QueryRow(`SELECT state, reason, lease_id, detail FROM resource_states WHERE device = ? AND resource = ?`,
				"mac1", "echo").Scan(&state, &reason, &owner, &detail); err != nil {
				t.Fatal(err)
			}
			if state != tc.state || reason != tc.reason || owner != tc.leaseID || detail != tc.detail {
				t.Fatalf("rejected heal changed resource state: got %q/%q/%q/%q want %q/%q/%q/%q",
					state, reason, owner, detail, tc.state, tc.reason, tc.leaseID, tc.detail)
			}
			var audits int
			if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM reclaim_self_heal_audit`).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			if audits != 0 {
				t.Fatalf("rejected heal wrote %d audit rows", audits)
			}
		})
	}
}

// 一批自愈资源中任一状态不匹配时必须事务回滚，不能只释放先匹配的资源。
func TestApplyReclaimHealRejectsBatchAtomically(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	if err := h.g.writeQuarantined("mac1", "echo", quarantineReclaimFailed, "L_batch", inflightQuarantineDetail, false); err != nil {
		t.Fatal(err)
	}
	if err := h.g.writeQuarantined("mac1", "echo2", quarantineReclaimFailed, "L_other", inflightQuarantineDetail, false); err != nil {
		t.Fatal(err)
	}
	h.g.applyReclaimHeal("mac1", proto.WSMessage{
		Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: "L_batch",
		Resources: []string{"echo", "echo2"}, OriginalReason: inflightQuarantineDetail,
	})
	for _, resource := range []string{"echo", "echo2"} {
		var state, owner string
		if err := h.g.db.QueryRow(`SELECT state, lease_id FROM resource_states WHERE device = ? AND resource = ?`,
			"mac1", resource).Scan(&state, &owner); err != nil {
			t.Fatal(err)
		}
		if state != lease.StateQuarantined {
			t.Fatalf("resource %s state=%q, want quarantine after batch rejection", resource, state)
		}
		wantLease := "L_batch"
		if resource == "echo2" {
			wantLease = "L_other"
		}
		if owner != wantLease {
			t.Fatalf("resource %s lease_id=%q, want %q", resource, owner, wantLease)
		}
	}
	var audits int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM reclaim_self_heal_audit`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 0 {
		t.Fatalf("rejected batch wrote %d audit rows", audits)
	}
}
