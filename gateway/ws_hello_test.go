package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestVersionMismatchHelloPreservesBootAndLease(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
	}{
		{"online", proto.DeviceOnline, proto.DeviceOnline},
		{"offline", proto.DeviceOffline, proto.DeviceVersionMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			t.Cleanup(func() { _ = h.srv.Close() })
			token := h.addDevice(t, "mac1")
			agent := h.createAgent(t, "mac1:echo")
			const boot = "boot_original"
			hello := encodeReconcileHello(boot)

			// The client closing its socket does not prove dropConn finished.
			// Observe the original handler returning before testing the offline case.
			originalDone := make(chan struct{})
			handler := h.g.Handler()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(originalDone)
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			old := dialReconcilePeer(t, &harness{url: server.URL}, token, hello)
			if msg := old.readFrame(t, "original hello"); msg.Type != "hello_ok" || msg.ProtocolVersion != "5" {
				t.Fatalf("original hello reply=%+v, want hello_ok for protocol 5", msg)
			}
			id := leaseRawID(leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
				"device": "mac1", "resource": "echo",
			}, http.StatusOK)))
			checkGrant := func(peer *fakeNodeConn, stage string) {
				t.Helper()
				msg := peer.readFrame(t, stage)
				if msg.Type != proto.WSLeaseUpdate || msg.Op != "grant" || msg.Lease == nil || msg.Lease.ID != id {
					t.Fatalf("%s: frame=%+v, want grant for lease %s", stage, msg, id)
				}
			}
			checkGrant(old, "initial grant")
			disconnectOriginal := func() {
				t.Helper()
				if err := old.conn.CloseNow(); err != nil {
					t.Fatal(err)
				}
				select {
				case <-originalDone:
				case <-time.After(5 * time.Second):
					t.Fatal("original WebSocket handler did not finish")
				}
			}
			if tc.before == proto.DeviceOffline {
				disconnectOriginal()
			}
			before, err := h.g.getDevice("mac1")
			if err != nil || before.Status != tc.before || before.BootID != boot || before.ProtocolVersion != "5" {
				t.Fatalf("device before reject=%+v err=%v, want %s/%s/5", before, err, tc.before, boot)
			}

			wrong := dialReconcilePeer(t, h, token, []byte(`{"type":"hello","protocol_version":"4","device":"mac1","boot_id":"boot_other"}`))
			if msg := wrong.readFrame(t, "version mismatch"); msg.Type != "hello_reject" || msg.Reason != proto.DeviceVersionMismatch || msg.GatewayVersion != "5" || msg.NodeVersion != "4" {
				t.Fatalf("version mismatch reply=%+v", msg)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, _, err := wrong.conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("version mismatch close=%v, want policy violation", err)
			}
			after, err := h.g.getDevice("mac1")
			want := *before
			want.Status = tc.after
			if err != nil || *after != want {
				t.Errorf("device after reject=%+v err=%v, want %+v", after, err, want)
			}

			if tc.before == proto.DeviceOnline {
				disconnectOriginal()
			}
			peer := dialReconcilePeer(t, h, token, hello)
			if msg := peer.readFrame(t, "same-boot reconnect"); msg.Type != "hello_ok" {
				t.Fatalf("reconnect reply=%+v, want hello_ok", msg)
			}
			l, err := h.g.getLease(id)
			if err != nil || l.ReleasedAt != nil || l.ReclaimPendingAt != nil || l.ReclaimReason != "" {
				t.Fatalf("same-boot reconnect changed active lease: %+v err=%v", l, err)
			}
			checkGrant(peer, "same-boot grant")
		})
	}
}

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
			assertBootFault(t, h, "mac1", "echo", "old-boot", "old boot failure")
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

func TestReplacementHelloRechecksLeaseAndReclaimAfterCollect(t *testing.T) {
	h := startGateway(t)
	const device = "mac1"
	oldToken := h.addDevice(t, device)
	old := dialReconcilePeer(t, h, oldToken, encodeReconcileHello("old-boot"))
	if msg := old.readFrame(t, "old hello"); msg.Type != "hello_ok" {
		t.Fatalf("old hello reply=%+v", msg)
	}
	agent := h.createAgent(t, device+":echo")
	pairingID, candidate := collectReplacementForHello(t, h, agent, device)
	before, err := h.g.getDevice(device)
	if err != nil {
		t.Fatal(err)
	}

	handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": device, "resource": "echo"}, http.StatusOK))
	leaseID := leaseRawID(handle)
	if grant := old.readFrame(t, "active lease grant"); grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" || grant.Lease == nil || grant.Lease.ID != leaseID {
		t.Fatalf("grant=%+v, want lease %s", grant, leaseID)
	}
	const callID = "replacement-busy-call"
	h.do(t, agent, http.MethodPost, "/v1/calls", map[string]any{
		"call_id": callID, "lease_id": handle, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{}`), "wait": false,
	}, http.StatusOK)
	if renewal := old.readFrame(t, "call lease renewal"); renewal.Type != proto.WSLeaseUpdate || renewal.Op != "grant" || renewal.Lease == nil || renewal.Lease.ID != leaseID {
		t.Fatalf("unexpected lease renewal: %+v", renewal)
	}
	call := old.readFrame(t, "active call dispatch")
	if call.Type != "call" || call.CallID != callID || call.DispatchID == "" {
		t.Fatalf("unexpected call dispatch: %+v", call)
	}
	candidateHello := encodeReconcileHello("candidate-boot")
	requireBusyClose := func(stage string) {
		t.Helper()
		peer := dialReconcilePeer(t, h, candidate, candidateHello)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, _, err := peer.conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Errorf("%s: candidate hello got %v, want policy-violation close before hello_ok", stage, err)
		}
		after, err := h.g.getDevice(device)
		if err != nil || *after != *before {
			t.Fatalf("%s: busy hello changed device: before=%+v after=%+v err=%v", stage, before, after, err)
		}
		if _, err := h.g.lookupToken(oldToken); err != nil {
			t.Fatalf("%s: old token was revoked: %v", stage, err)
		}
		if state, err := h.g.pairingState(pairingID); err != nil || state != pairingApproved {
			t.Fatalf("%s: pairing state=%q err=%v, want approved", stage, state, err)
		}
	}
	requireBusyClose("active lease")
	l, err := h.g.getLease(leaseID)
	if err != nil || l.ReleasedAt != nil || l.ReclaimPendingAt != nil || l.ReclaimReason != "" {
		t.Fatalf("busy hello changed active lease: %+v err=%v", l, err)
	}
	assertOccupancy(t, h.g.db, leaseID, "echo", true, true)
	callStatusIs(t, h, agent, callID, proto.CallRunning)
	old.send(t, proto.WSMessage{Type: proto.WSCallResult, DispatchID: call.DispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)})
	if ack := old.readFrame(t, "call result ack"); ack.Type != proto.WSCallResultAck || ack.DispatchID != call.DispatchID {
		t.Fatalf("unexpected call result ack: %+v", ack)
	}
	callStatusIs(t, h, agent, callID, proto.CallSucceeded)

	h.do(t, agent, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
	if release := old.readFrame(t, "lease release"); release.Type != proto.WSLeaseUpdate || release.Op != "release" || release.Lease == nil || release.Lease.ID != leaseID {
		t.Fatalf("unexpected lease release: %+v", release)
	}
	reclaim := old.readFrame(t, "lease reclaim")
	if reclaim.Type != proto.WSReclaim || reclaim.LeaseID != leaseID || reclaim.ReclaimID == "" || reclaim.Reason != proto.ReclaimRelease {
		t.Fatalf("unexpected reclaim: %+v", reclaim)
	}
	assertOccupancy(t, h.g.db, leaseID, "echo", false, true)
	requireBusyClose("pending reclaim")
	old.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Device: device, LeaseID: leaseID, Op: reclaim.Reason,
		ReclaimID: reclaim.ReclaimID, BootID: "old-boot", Status: proto.ReclaimOK,
	})
	// The gateway persists this wire result asynchronously; wait for the actual completion.
	waitFor(t, "release reclaim committed", func() bool {
		l, err := h.g.getLease(leaseID)
		return err == nil && l.ReleasedAt != nil && l.ReclaimPendingAt == nil
	})
	assertOccupancy(t, h.g.db, leaseID, "echo", false, false)
	peer := dialReconcilePeer(t, h, candidate, candidateHello)
	if reply := peer.readFrame(t, "unblocked candidate hello"); reply.Type != "hello_ok" {
		t.Fatalf("candidate reply=%+v after reclaim", reply)
	}
	after, err := h.g.getDevice(device)
	if err != nil || after.NodeTokenID == before.NodeTokenID || after.BootID != "candidate-boot" {
		t.Fatalf("successful hello did not take over: device=%+v err=%v", after, err)
	}
	if _, err := h.g.lookupToken(oldToken); !proto.Is(err, proto.UNAUTHORIZED) {
		t.Fatalf("old token lookup=%v after takeover, want unauthorized", err)
	}
}

func TestWSDeviceStatusInFlightCannotCrossReplacementHello(t *testing.T) {
	h := startGateway(t)
	const device, boot = "mac1", "same-boot"
	oldToken := h.addDevice(t, device)
	agent := h.createAgent(t, device+":echo")
	_, candidate := collectReplacementForHello(t, h, agent, device)

	// Observe the old handler actually finishing, not merely a close frame from the new handler.
	exited := make(chan struct{}, 2)
	handler := h.g.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { exited <- struct{}{} }()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	ws := &harness{url: server.URL}
	old := dialReconcilePeer(t, ws, oldToken, encodeReconcileHello(boot))
	if reply := old.readFrame(t, "old hello"); reply.Type != "hello_ok" {
		t.Fatalf("old hello reply=%+v", reply)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// 暂停点归因于旧会话的状态帧本身：帧已读出、处理未开始（ws.go readLoop）。
	// 不借共享网关时钟做一次性暂停——其它路径的 Now() 调用（如 hello 后的
	// 队列 pump）可能抢占时钟暂停点，让暂停落在错误 goroutine 上。
	entered := make(chan struct{}, 1)
	hold := make(chan struct{})
	testWSDeviceStatusEntered = entered
	testWSDeviceStatusHold = hold
	t.Cleanup(func() {
		testWSDeviceStatusEntered = nil
		testWSDeviceStatusHold = nil
		atomic.StoreUint32(&testWSDeviceStatusClaim, 0)
		select {
		case <-hold:
		default:
			close(hold)
		}
	})
	resume := sync.OnceFunc(func() { close(hold) })
	defer resume()
	// The permission_missing / desktop_only wire fields are recorded in node/desktop_permission_health_test.go.
	late := []byte(`{"type":"device_status","status":"permission_missing","desktop_only":true,"boot_id":"same-boot","resource_readiness":[{"resource":"echo","ready":false,"seq":9,"reason":"old session"}]}`)
	if err := old.conn.Write(ctx, websocket.MessageText, late); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("old status frame did not reach the pre-write pause")
	}
	current := dialReconcilePeer(t, ws, candidate, encodeReconcileHello(boot))
	if reply := current.readFrame(t, "replacement hello while old status is paused"); reply.Type != "hello_ok" {
		t.Fatalf("replacement hello reply=%+v", reply)
	}
	before, err := h.g.getDevice(device)
	if err != nil || before.Status != proto.DeviceOnline {
		t.Fatalf("replacement device=%+v err=%v, want online", before, err)
	}
	resume()
	if _, _, err := old.conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("old connection close=%v, want going away", err)
	}
	waitExit := func() {
		t.Helper()
		select {
		case <-exited:
		case <-ctx.Done():
			t.Fatal("WebSocket handler did not finish")
		}
	}
	waitExit()

	after, err := h.g.getDevice(device)
	if err != nil || *after != *before {
		t.Errorf("stale status changed device: before=%+v after=%+v err=%v", before, after, err)
	}
	h.g.mu.Lock()
	desktopOnly := h.g.desktopOnly[device]
	h.g.mu.Unlock()
	if desktopOnly {
		t.Error("stale status overwrote the replacement's desktopOnly=false")
	}
	// Same-boot takeover: the boot-ID check alone cannot reject the old frame's readiness.
	if state, _, _ := readResourceRow(t, h, device, "echo"); state != lease.StateAvailable {
		t.Errorf("stale readiness changed echo to %s", state)
	}
	if err := current.conn.CloseNow(); err != nil {
		t.Fatal(err)
	}
	waitExit()
}

func collectReplacementForHello(t *testing.T, h *harness, agent, device string) (id, token string) {
	t.Helper()
	grant, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	id, secret, _, err := h.g.createPairingWithReplace(grant.tokenID, 600, device)
	if err != nil {
		t.Fatal(err)
	}
	const session = "replace-session"
	if err := h.g.redeemPairing(id, secret, session, device, "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(id, nil); err != nil {
		t.Fatal(err)
	}
	raw := pairPOSTStatus(t, h, "/v1/pair/collect", map[string]string{"pairing_id": id, "session_key": session}, http.StatusOK)
	var issued struct {
		Device    string `json:"device"`
		NodeToken string `json:"node_token"`
		State     string `json:"state"`
	}
	if err := json.Unmarshal(raw, &issued); err != nil || issued.State != pairingApproved || issued.Device != device || issued.NodeToken == "" {
		t.Fatalf("invalid collect response: state=%s device=%s decode=%v", issued.State, issued.Device, err)
	}
	return id, issued.NodeToken
}

// 契约 §2.4（agent-config#7621）：节点首次以该令牌成功建立 WebSocket 时，配对 state=`consumed`。
func TestApprovedPairingConsumedOnlyAfterHello(t *testing.T) {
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
	check := func(want string) {
		t.Helper()
		if state, err := h.g.pairingState(id); err != nil || state != want {
			t.Fatalf("pairing=%q err=%v, want %s", state, err, want)
		}
	}
	check(pairingApproved)
	done := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		h.g.Handler().ServeHTTP(w, r)
	}))
	defer server.Close()
	wait := func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not finish")
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/v1/node/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		t.Fatal("unexpected upgrade")
	}
	wait()
	check(pairingApproved)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	conn := dial()
	if err := conn.CloseNow(); err != nil {
		t.Fatal(err)
	}
	wait()
	check(pairingApproved)
	for _, payload := range []string{
		`{"type":"hello","protocol_version":"5","device":"other"}`,
		`{"type":"hello","protocol_version":"4","device":"mac1"}`,
		`{"type":"device_status"}`,
	} {
		conn := dial()
		if err := conn.Write(ctx, websocket.MessageText, []byte(payload)); err != nil {
			t.Fatal(err)
		}
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				break
			}
		}
		conn.CloseNow()
		wait()
		check(pairingApproved)
	}
	hello := proto.WSMessage{Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "first-boot", InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo"}}
	dialReadinessBoot(t, h, token, hello)
	check(pairingConsumed)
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

// 网关重启（内存 readiness.boot 清空、SQLite 保留）后，节点以相同 boot_id 重连：
// 既有 boot_readiness 故障行必须保留并在 hello_ok 里重新提示，未释放租约不得被
// 标待回收。同启动代的唯一真源是 devices.boot_id 持久化旧值，不是易失内存。
func TestGatewayRestartSameBootHelloKeepsBootReadiness(t *testing.T) {
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := startGatewayAt(t, dir)
	h.admin = admin
	token := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	// 未释放且未过期的租约：同代重连不得被重启恢复或 hello 对账标待回收。
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"lse_same_boot", "mac1", agent, 3600, time.Now().Unix()-60, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	const boot = "boot_same_gen"
	dialReadinessBoot(t, h, token, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: boot,
		InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo", "exec": "exec"},
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: false, Reason: "probe failed", Seq: 1}},
	})
	assertBootFault(t, h, "mac1", "echo", boot, "probe failed")
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, reason, updated_at)
		VALUES ('mac1', 'exec', 'tool_unavailable', 'reclaim health failed', 1)`); err != nil {
		t.Fatal(err)
	}
	closeGateway(t, h)

	// 重启后同代重连：节点未重启，不发新的 readiness 条目。
	h = startGatewayAt(t, dir)
	h.admin = admin
	_, reply := dialReadinessBoot(t, h, token, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: boot,
		InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo", "exec": "exec"},
	})
	assertBootFault(t, h, "mac1", "echo", boot, "probe failed")
	state, reason, _ := readResourceRow(t, h, "mac1", "echo")
	if state != lease.StateToolUnavail || reason != "probe failed" {
		t.Fatalf("after restart same-boot hello state=%q reason=%q; want fault row preserved", state, reason)
	}
	if !slices.Equal(reply.ResourceReadiness, []proto.ResourceReadiness{{Resource: "echo"}, {Resource: "exec"}}) {
		t.Fatalf("hello_ok readiness=%+v; want both boot and reclaim faults re-hinted after restart", reply.ResourceReadiness)
	}
	if state, reason, _ := readResourceRow(t, h, "mac1", "exec"); state != lease.StateToolUnavail || reason != "reclaim health failed" {
		t.Fatalf("same-boot hello did not preserve persistent fault: %s / %s", state, reason)
	}
	var pending sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = 'lse_same_boot'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending.Valid {
		t.Fatalf("same-boot hello marked lease reclaim-pending at %d; must not", pending.Int64)
	}
}
