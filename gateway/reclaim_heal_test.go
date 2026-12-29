package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	desktopdecl "github.com/zlxlabs/agent-remote-use/adapter/desktop/decl"
	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
	webbridgedecl "github.com/zlxlabs/agent-remote-use/adapter/webbridge/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const inflightQuarantineDetail = "inflight: inflight calls did not return during reclaim"

type e2eHealInvoker struct {
	decl     proto.AdapterDecl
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

func (i *e2eHealInvoker) Decl() proto.AdapterDecl { return i.decl }

// E2E：真实节点在调用返回后发出证明，网关恢复资源并保留卡死证据。
func TestE2EInflightReturnSelfHealsThroughGatewayAndNode(t *testing.T) {
	for _, tc := range []struct {
		name, resource, tool string
		decl                 proto.AdapterDecl
		revoke, mixed        bool
	}{
		{"release", "echo", "echo", echodecl.Declaration, false, false},
		{"revoke", "desktop:agent-desktop", "list-windows", desktopdecl.Declaration, true, false},
		{"browser and fs", "browser:webbridge:work", "list_tabs", webbridgedecl.Declaration, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quarantined, accepted := make(chan struct{}, 1), make(chan struct{}, 1)
			previous := log.Writer()
			log.SetOutput(testLogSink(func(p []byte) {
				switch {
				case strings.Contains(string(p), "reclaim quarantined: inflight calls did not return during reclaim"):
					quarantined <- struct{}{}
				case strings.Contains(string(p), "reclaim-self-heal accepted resource="+tc.resource):
					accepted <- struct{}{}
				}
			}))
			t.Cleanup(func() { log.SetOutput(previous) })
			h := startGateway(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			healFrame := make(chan []byte, 1)
			resultFrame := make(chan []byte, 1)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				peer, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer peer.CloseNow()
				upstream, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.url, "http")+r.URL.Path,
					&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {r.Header.Get("Authorization")}}})
				if err != nil {
					t.Error(err)
					return
				}
				pump := func(from, to *websocket.Conn, fromNode bool) {
					defer from.CloseNow()
					defer to.CloseNow()
					for {
						typ, payload, err := from.Read(ctx)
						if err != nil {
							return
						}
						if fromNode {
							var frame struct {
								Type string `json:"type"`
							}
							if err := json.Unmarshal(payload, &frame); err != nil {
								t.Error(err)
								return
							}
							if frame.Type == "reclaim_result" {
								select {
								case resultFrame <- payload:
								case <-ctx.Done():
									return
								}
							}
							if frame.Type == "reclaim_healed" {
								select {
								case healFrame <- payload:
								case <-ctx.Done():
									return
								}
							}
						}
						if err := to.Write(ctx, typ, payload); err != nil {
							return
						}
					}
				}
				var down sync.WaitGroup
				down.Go(func() { pump(upstream, peer, false) })
				pump(peer, upstream, true)
				down.Wait()
			}))
			t.Cleanup(proxy.Close)
			nodeToken := h.addDevice(t, "mac1")
			inv := &e2eHealInvoker{decl: tc.decl, entered: make(chan struct{}, 1), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(inv.release) })
			defer release()
			connected := make(chan struct{}, 1)
			adapters := map[string]node.Invoker{tc.resource: inv}
			if tc.mixed {
				adapters[lease.ResourceDesktop] = &e2eHealInvoker{decl: desktopdecl.Declaration}
			}
			n, err := node.New(node.Config{
				GatewayURL: proxy.URL, Token: nodeToken, Device: "mac1", DataDir: t.TempDir(),
				Adapters: adapters,
				Decls:    []proto.AdapterDecl{tc.decl}, AllowFS: tc.mixed,
				Connected: connected, DrainTimeout: 20 * time.Millisecond, AbortGrace: 10 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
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

			resources := []string{tc.resource}
			grants := []string{"mac1:" + tc.resource}
			if tc.mixed {
				resources = append(resources, lease.ResourceFS)
				grants = append(grants, "mac1:"+lease.ResourceFS)
			}
			agent := h.createAgent(t, grants...)
			leaseID := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
				"device": "mac1", "resources": resources, "ttl_seconds": 300,
			}, http.StatusOK))
			callDone := make(chan []byte, 1)
			go func() {
				body, _ := json.Marshal(map[string]any{
					"call_id": "c_self_heal_e2e", "lease_id": leaseID,
					"resource": tc.resource, "tool": tc.tool, "params": json.RawMessage(`{}`),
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
			if tc.revoke {
				h.do(t, h.admin, "POST", "/v1/admin/leases/revoke", map[string]string{"lease_id": leaseRawID(leaseID)}, http.StatusOK)
			} else {
				h.do(t, agent, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseID}, http.StatusOK)
			}
			select {
			case payload := <-resultFrame:
				var frame proto.WSMessage
				if err := json.Unmarshal(payload, &frame); err != nil || frame.Status != proto.ReclaimQuarantine || len(frame.ResourceVerdicts) != len(resources) || len(frame.ReclaimStuckCalls) != 1 {
					t.Fatalf("actual node reclaim_result=%s err=%v", payload, err)
				}
				for _, v := range frame.ResourceVerdicts {
					if !slices.Contains(resources, v.Resource) || v.FailedStep != proto.ReclaimStepInflight ||
						v.Resource == tc.resource && (v.ActorPossible == nil || !*v.ActorPossible) {
						t.Fatalf("actual node reclaim verdict=%+v", v)
					}
				}
			case <-ctx.Done():
				t.Fatal("node did not send reclaim_result")
			}
			select {
			case <-quarantined:
			case <-ctx.Done():
				t.Fatal("gateway did not record the inflight quarantine")
			}
			var state, reason, owner, detail string
			if err := h.g.db.QueryRow(`SELECT state, reason, lease_id, detail FROM resource_states WHERE device = 'mac1' AND resource = ?`, tc.resource).
				Scan(&state, &reason, &owner, &detail); err != nil || state != lease.StateQuarantined ||
				reason != quarantineReclaimFailed || owner != leaseRawID(leaseID) || detail != inflightQuarantineDetail {
				t.Fatalf("initial resource state=%q/%q/%q/%q err=%v", state, reason, owner, detail, err)
			}
			if tc.mixed {
				desktopAgent := h.createAgent(t, "mac1:"+lease.ResourceDesktop)
				if body := acquireBody(t, h, desktopAgent, map[string]any{"device": "mac1", "resource": lease.ResourceDesktop}, http.StatusServiceUnavailable); errCode(t, body) != proto.DEVICE_UNAVAILABLE {
					t.Fatalf("unreturned browser call must still block desktop: %s", body)
				}
				assertOccupancy(t, h.g.db, owner, lease.ResourceFS, false, true)
				var failed bool
				if err := h.g.db.QueryRow(`SELECT reclaim_failed_at IS NOT NULL FROM lease_resources WHERE lease_id = ? AND resource = ?`, owner, lease.ResourceFS).Scan(&failed); err != nil || !failed {
					t.Fatalf("companion quarantine failed=%t err=%v", failed, err)
				}
			}
			var dispatchID, bootID string
			if err := h.g.db.QueryRow(`SELECT s.dispatch_id, s.boot_id FROM reclaim_stuck_calls s
		JOIN calls c ON c.dispatch_id = s.dispatch_id AND c.lease_id = s.lease_id
		WHERE s.lease_id = ? AND s.resource = ? AND c.call_id = 'c_self_heal_e2e'`, owner, tc.resource).
				Scan(&dispatchID, &bootID); err != nil || dispatchID == "" || bootID == "" {
				t.Fatalf("initial stuck call=%q boot=%q err=%v", dispatchID, bootID, err)
			}
			release()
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
			select {
			case payload := <-healFrame:
				var evidence struct {
					BootID string   `json:"boot_id"`
					IDs    []string `json:"returned_dispatch_ids"`
				}
				if err := json.Unmarshal(payload, &evidence); err != nil || evidence.BootID != bootID || !slices.Equal(evidence.IDs, []string{dispatchID}) {
					t.Fatalf("node's actual reclaim_healed frame=%s err=%v; want boot %q and dispatch %q", payload, err, bootID, dispatchID)
				}
			case <-ctx.Done():
				t.Fatal("node did not send reclaim_healed")
			}
			select {
			case <-accepted:
			case <-ctx.Done():
				t.Fatal("gateway did not accept the heal sent by the node")
			}
			if tc.revoke {
				state, reason, _ := readResourceRow(t, h, "mac1", tc.resource)
				if state != lease.StateQuarantined || reason != proto.ReclaimRevoke {
					t.Fatalf("healed state=%q reason=%q", state, reason)
				}
				assertOccupancy(t, h.g.db, owner, tc.resource, false, true)
				h.do(t, agent, "POST", "/v1/leases/clear-quarantine", map[string]string{"lease": leaseID}, http.StatusConflict)
			} else {
				if err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = 'mac1' AND resource = ?`, tc.resource).Scan(&state); err != sql.ErrNoRows {
					t.Fatalf("healed state=%q err=%v", state, err)
				}
				acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": tc.resource}, http.StatusOK)
			}
			var audits, retained int
			if err := h.g.db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM reclaim_self_heal_audit WHERE lease_id = ? AND original_reason = ?),
		(SELECT COUNT(*) FROM reclaim_stuck_calls WHERE lease_id = ? AND dispatch_id = ? AND boot_id = ?)`,
				owner, quarantineReclaimFailed+": "+inflightQuarantineDetail, owner, dispatchID, bootID).Scan(&audits, &retained); err != nil {
				t.Fatal(err)
			}
			if tc.mixed {
				assertOccupancy(t, h.g.db, owner, lease.ResourceFS, false, false)
				assertOccupancy(t, h.g.db, owner, tc.resource, false, false)
				var failed bool
				if err := h.g.db.QueryRow(`SELECT reclaim_failed_at IS NOT NULL FROM lease_resources WHERE lease_id = ? AND resource = ?`, owner, lease.ResourceFS).Scan(&failed); err != nil || failed {
					t.Fatalf("healed companion failure marker=%t err=%v", failed, err)
				}
			}
			if audits != len(resources) || retained != 1 || inv.cleanups.Load() != 1 {
				t.Fatalf("audit rows=%d, evidence rows=%d, cleanups=%d, want %d/1/1", audits, retained, inv.cleanups.Load(), len(resources))
			}
		})
	}
}

// #337: 仅已返回集合覆盖目标资源的所有卡死调用、且启动代一致时才放行。
func TestApplyReclaimHealRequiresReturnedProof(t *testing.T) {
	const connectedBoot = "boot_inflight" // dialFakeNode 的真实 hello。
	for _, tc := range []struct {
		name, stateBoot, stuckBoot, healBoot string
		ids                                  *[]string
		accepted                             bool
	}{
		{"complete proof", connectedBoot, connectedBoot, connectedBoot, &[]string{"d_one", "d_two"}, true},
		{"one call still unproven", connectedBoot, connectedBoot, connectedBoot, &[]string{"d_one"}, false},
		{"missing field", connectedBoot, connectedBoot, connectedBoot, nil, false},
		{"restarted since quarantine", "old", "old", connectedBoot, &[]string{"d_one", "d_two"}, false},
		{"frame impersonates old boot", "old", "old", "old", &[]string{"d_one", "d_two"}, false},
		{"recorded in another boot", connectedBoot, "old", connectedBoot, &[]string{"d_one", "d_two"}, false},
		{"legacy stuck record", connectedBoot, "", connectedBoot, &[]string{"d_one", "d_two"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			peer := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo"})
			if err := h.g.persistQuarantine(h.g.db, "mac1", "echo", quarantineReclaimFailed, "L_proof", inflightQuarantineDetail, tc.stateBoot, false, nil); err != nil {
				t.Fatal(err)
			}
			// 缺字段用无卡死行检验，不能被当作合法的空集合。
			if tc.ids != nil {
				if err := h.g.saveReclaimStuckCallsLocked("L_proof", tc.stuckBoot, []proto.ReclaimStuckCall{
					{DispatchID: "d_one", Resource: "echo", Tool: "echo"},
					{DispatchID: "d_two", Resource: "echo", Tool: "echo"},
					{DispatchID: "d_other", Resource: "echo2", Tool: "echo"},
				}); err != nil {
					t.Fatal(err)
				}
			}
			verdict := make(chan bool, 1)
			previous := log.Writer()
			log.SetOutput(testLogSink(func(p []byte) {
				switch {
				case strings.Contains(string(p), "reclaim-self-heal accepted resource=echo"):
					verdict <- true
				case strings.Contains(string(p), "reclaim-self-heal rejected"):
					verdict <- false
				}
			}))
			t.Cleanup(func() { log.SetOutput(previous) })
			peer.send(t, proto.WSMessage{
				Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: "L_proof", BootID: tc.healBoot,
				Resources: []string{"echo"}, OriginalReason: inflightQuarantineDetail, ReturnedDispatchIDs: tc.ids,
			})
			select {
			case got := <-verdict:
				if got != tc.accepted {
					t.Errorf("acceptance log=%t, want %t", got, tc.accepted)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("gateway did not process the heal frame")
			}
			wantAudits := 0
			if tc.accepted {
				wantAudits = 1
				var state string
				if err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = 'mac1' AND resource = 'echo'`).Scan(&state); err != sql.ErrNoRows {
					t.Fatalf("healed quarantine still has row state=%q err=%v", state, err)
				}
			} else {
				assertResourceState(t, h, "mac1", "echo", lease.StateQuarantined)
			}
			var audits int
			if err := h.g.db.QueryRow(`SELECT COUNT(*) FROM reclaim_self_heal_audit WHERE lease_id = 'L_proof'`).Scan(&audits); err != nil || audits != wantAudits {
				t.Fatalf("audits=%d err=%v; want %d", audits, err, wantAudits)
			}
		})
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
				if err := h.g.persistQuarantine(h.g.db, "mac1", "echo", tc.reason, tc.leaseID, tc.detail, "boot", false, nil); err != nil {
					t.Fatal(err)
				}
			} else if err := h.g.setResourceState("mac1", "echo", tc.state); err != nil {
				t.Fatal(err)
			}
			h.g.applyReclaimHeal("mac1", proto.WSMessage{
				Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: tc.msgLeaseID, BootID: "boot",
				Resources: []string{"echo"}, OriginalReason: inflightQuarantineDetail, ReturnedDispatchIDs: &[]string{},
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
	if err := h.g.persistQuarantine(h.g.db, "mac1", "echo", quarantineReclaimFailed, "L_batch", inflightQuarantineDetail, "boot", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.g.persistQuarantine(h.g.db, "mac1", "echo2", quarantineReclaimFailed, "L_other", inflightQuarantineDetail, "boot", false, nil); err != nil {
		t.Fatal(err)
	}
	h.g.applyReclaimHeal("mac1", proto.WSMessage{
		Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: "L_batch", BootID: "boot",
		Resources: []string{"echo", "echo2"}, OriginalReason: inflightQuarantineDetail, ReturnedDispatchIDs: &[]string{},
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

func TestApplyReclaimHealValidatesCompanionBootAndReturnedCallsAtomically(t *testing.T) {
	const browser = "browser:webbridge:work"
	for _, tc := range []struct {
		name, companionBoot string
		returned            []string
		accept              bool
	}{
		{"legacy companion without boot", "", []string{"d_browser"}, false},
		{"companion failed in another boot", "old", []string{"d_browser"}, false},
		{"same boot without returned call", "boot", []string{}, false},
		{"same boot with returned call", "boot", []string{"d_browser"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			_ = dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{browser: "webbridge", lease.ResourceFS: "fs"})
			agent := h.createAgent(t, "mac1:"+browser, "mac1:"+lease.ResourceFS)
			resources := []string{browser, lease.ResourceFS}
			handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resources": resources}, http.StatusOK))
			h.do(t, agent, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
			id := leaseRawID(handle)
			if err := h.g.persistQuarantine(h.g.db, "mac1", browser, quarantineReclaimFailed, id, inflightQuarantineDetail, "boot", false, nil); err != nil {
				t.Fatal(err)
			}
			if err := h.g.persistQuarantine(h.g.db, "mac1", lease.ResourceFS, quarantineReclaimFailed, id, inflightQuarantineDetail, tc.companionBoot, false, nil); err != nil {
				t.Fatal(err)
			}
			if err := h.g.saveReclaimStuckCallsLocked(id, "boot", []proto.ReclaimStuckCall{{Resource: browser, DispatchID: "d_browser", Tool: "list_tabs"}}); err != nil {
				t.Fatal(err)
			}
			h.g.applyReclaimHeal("mac1", proto.WSMessage{LeaseID: id, Device: "mac1", BootID: "boot", Resources: resources, ReturnedDispatchIDs: &tc.returned})
			for _, resource := range resources {
				assertOccupancy(t, h.g.db, id, resource, false, !tc.accept)
			}
			var audits int
			if err := h.g.db.QueryRow(`SELECT COUNT(*) FROM reclaim_self_heal_audit WHERE lease_id = ?`, id).Scan(&audits); err != nil {
				t.Fatal(err)
			}
			wantAudits := 0
			if tc.accept {
				wantAudits = len(resources)
			}
			if audits != wantAudits {
				t.Fatalf("settled %d audit rows, want %d", audits, wantAudits)
			}
		})
	}
}

func TestReclaimHealAcceptsTruncatedDetail(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	original := "inflight: " + strings.Repeat("x", 250)
	if err := h.g.persistQuarantine(h.g.db, "mac1", "echo", quarantineReclaimFailed, "L_long", original, "boot", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.g.saveReclaimStuckCallsLocked("L_long", "boot", []proto.ReclaimStuckCall{{DispatchID: "d_long", Resource: "echo", Tool: "echo"}}); err != nil {
		t.Fatal(err)
	}
	h.g.applyReclaimHeal("mac1", proto.WSMessage{Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: "L_long", BootID: "boot", Resources: []string{"echo"}, OriginalReason: original, ReturnedDispatchIDs: &[]string{"d_long"}})
	state, _, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateAvailable {
		t.Fatalf("state=%s, want available after proved heal", state)
	}
	if err := h.g.persistQuarantine(h.g.db, "mac1", "echo", quarantineReclaimFailed, "L_no_proof", original, "boot", false, nil); err != nil {
		t.Fatal(err)
	}
	h.g.applyReclaimHeal("mac1", proto.WSMessage{Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: "L_no_proof", BootID: "boot", Resources: []string{"echo"}, OriginalReason: original, ReturnedDispatchIDs: &[]string{}})
	state, _, _ = readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateQuarantined {
		t.Fatalf("heal without stuck-call evidence changed state to %s", state)
	}

}

func TestReclaimHealPreservesRevokedDesktop(t *testing.T) {
	const desktop = "desktop:agent-desktop"
	for _, reason := range []string{proto.ReclaimRevoke, proto.ReclaimRelease} {
		t.Run(reason, func(t *testing.T) {
			h := startGateway(t)
			h.addDevice(t, "mac1")
			setOnline(t, h, "mac1")
			h.declareResources(t, "mac1", desktop)
			owner := h.createAgent(t, "mac1:"+desktop)
			id := leaseRawID(pendingLease(t, h, owner, desktop, reason, "rcl_heal"))
			if err := h.g.persistQuarantine(h.g.db, "mac1", desktop, quarantineReclaimFailed, id, inflightQuarantineDetail, "boot", false, nil); err != nil {
				t.Fatal(err)
			}
			if err := h.g.saveReclaimStuckCallsLocked(id, "boot", []proto.ReclaimStuckCall{{DispatchID: "d_heal", Resource: desktop, Tool: "desktop"}}); err != nil {
				t.Fatal(err)
			}
			h.g.applyReclaimHeal("mac1", proto.WSMessage{Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: id, BootID: "boot", Resources: []string{desktop}, OriginalReason: inflightQuarantineDetail, ReturnedDispatchIDs: &[]string{"d_heal"}})
			state, gotReason, _ := readResourceRow(t, h, "mac1", desktop)
			if reason == proto.ReclaimRevoke && (state != lease.StateQuarantined || gotReason != reason) {
				t.Fatalf("state=%s reason=%s, want revoked quarantine", state, gotReason)
			}
			if reason == proto.ReclaimRelease && state != lease.StateAvailable {
				t.Fatalf("state=%s, want available", state)
			}
		})
	}
}

// Two partial releases use actual lease, call, reclaim and clear entry points.
// The WS frame fields match the node-produced inflight frames exercised above.
func TestReclaimHealSeparatesSuccessiveOccupancies(t *testing.T) {
	for _, firstExit := range []string{"heal", "admin clear"} {
		t.Run(firstExit, func(t *testing.T) {
			h := startGateway(t)
			peer := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo", "fs": "fs"})
			agent := h.createAgent(t, "mac1:echo", "mac1:fs")
			handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resources": []string{"echo", "fs"}}, http.StatusOK))
			id := leaseRawID(handle)
			peer.readFrame(t, "initial grant")
			var oldDispatch string
			for round := 1; round <= 2; round++ {
				if round == 2 {
					h.do(t, agent, http.MethodPost, "/v1/leases/extend", map[string]any{"lease_id": handle, "add_resources": []string{"echo"}, "ttl_seconds": 60}, http.StatusOK)
					peer.readFrame(t, "reacquired grant")
				}
				callDone := make(chan error, 1)
				go func(round int) {
					body, err := json.Marshal(map[string]any{"call_id": "c_round_" + strconv.Itoa(round), "lease_id": handle, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{}`)})
					if err != nil {
						callDone <- err
						return
					}
					req, err := http.NewRequest(http.MethodPost, h.url+"/v1/calls", strings.NewReader(string(body)))
					if err != nil {
						callDone <- err
						return
					}
					req.Header.Set("Authorization", "Bearer "+agent)
					req.Header.Set("Content-Type", "application/json")
					resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
					if err != nil {
						callDone <- err
						return
					}
					defer resp.Body.Close()
					_, err = io.Copy(io.Discard, resp.Body)
					if err == nil && resp.StatusCode != http.StatusOK {
						err = fmt.Errorf("call HTTP status %d", resp.StatusCode)
					}
					callDone <- err
				}(round)
				update := peer.readFrame(t, "call lease update")
				if update.Type != proto.WSLeaseUpdate || update.Op != "grant" {
					t.Fatalf("call lease update=%+v", update)
				}
				call := peer.readFrame(t, "inflight call")
				if call.Type != "call" || call.DispatchID == "" || call.Resource != "echo" {
					t.Fatalf("call frame=%+v", call)
				}
				h.do(t, agent, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle, "resource": "echo"}, http.StatusOK)
				peer.readFrame(t, "partial release update")
				cmd := peer.readFrame(t, "partial reclaim")
				if cmd.Type != proto.WSReclaim || cmd.LeaseID != id || !slices.Equal(cmd.Resources, []string{"echo"}) {
					t.Fatalf("reclaim=%+v", cmd)
				}
				h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Op: cmd.Reason, LeaseID: id, Device: "mac1", BootID: "boot_inflight", Resources: cmd.Resources, ReclaimID: cmd.ReclaimID, Status: proto.ReclaimQuarantine, Error: "inflight calls did not return during reclaim", ResourceVerdicts: []proto.ResourceVerdict{{Resource: "echo", Clean: proto.CleanUnknown, FailedStep: proto.ReclaimStepInflight, Reason: "inflight calls did not return during reclaim"}}, ReclaimStuckCalls: []proto.ReclaimStuckCall{{DispatchID: call.DispatchID, Resource: "echo", Tool: "echo"}}})
				assertResourceState(t, h, "mac1", "echo", lease.StateQuarantined)
				peer.send(t, proto.WSMessage{Type: proto.WSCallResult, DispatchID: call.DispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)})
				ack := peer.readFrame(t, "call result ack")
				if ack.Type != proto.WSCallResultAck || ack.DispatchID != call.DispatchID {
					t.Fatalf("call ack=%+v", ack)
				}
				if err := <-callDone; err != nil {
					t.Fatal(err)
				}
				heal := proto.WSMessage{Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: id, BootID: "boot_inflight", Resources: []string{"echo"}, OriginalReason: inflightQuarantineDetail, ReturnedDispatchIDs: &[]string{call.DispatchID}}
				if round == 2 {
					old := heal
					old.ReturnedDispatchIDs = &[]string{oldDispatch}
					h.g.applyReclaimHeal("mac1", old)
					assertResourceState(t, h, "mac1", "echo", lease.StateQuarantined)
				}
				if round == 1 && firstExit == "admin clear" {
					h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/clear", map[string]string{"name": "mac1"}, http.StatusOK)
					clear := peer.readFrame(t, "admin clear")
					h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Op: clear.Op, LeaseID: id, Device: "mac1", Resources: clear.Resources, ReclaimID: clear.ReclaimID, Status: proto.ReclaimOK, ResourceVerdicts: []proto.ResourceVerdict{{Resource: "echo", Clean: proto.CleanProven, Ready: true}}})
				} else {
					h.g.applyReclaimHeal("mac1", heal)
				}
				state, _, _ := readResourceRow(t, h, "mac1", "echo")
				if state != lease.StateAvailable {
					t.Fatalf("round %d current heal/clear state=%s", round, state)
				}
				var settled sql.NullInt64
				if err := h.g.db.QueryRow(`SELECT settled_at FROM reclaim_stuck_calls WHERE lease_id=? AND dispatch_id=?`, id, call.DispatchID).Scan(&settled); err != nil || !settled.Valid {
					t.Fatalf("round %d settled=%v err=%v", round, settled, err)
				}
				oldDispatch = call.DispatchID
			}
			history, err := h.g.listReclaimStuckCallsByLease(id)
			if err != nil || len(history) != 2 {
				t.Fatalf("evidence history=%+v err=%v", history, err)
			}
			if err := h.g.saveReclaimStuckCallsLocked(id, "boot_inflight", []proto.ReclaimStuckCall{{DispatchID: oldDispatch, Resource: "echo", Tool: "echo"}}); err != nil {
				t.Fatal(err)
			}
			var settled sql.NullInt64
			if err := h.g.db.QueryRow(`SELECT settled_at FROM reclaim_stuck_calls WHERE lease_id=? AND dispatch_id=?`, id, oldDispatch).Scan(&settled); err != nil || settled.Valid {
				t.Fatalf("re-reported call settled=%v err=%v", settled, err)
			}
		})
	}
}
