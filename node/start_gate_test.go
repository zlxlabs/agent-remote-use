package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type pausedPrepare struct {
	prepareStage
	entered chan struct{}
	resume  chan struct{}
}

func (p pausedPrepare) run(env *callEnv) error {
	close(p.entered)
	<-p.resume
	return p.prepareStage.run(env)
}

func awaitGate[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func TestUpstreamStartGateAfterAuthorize(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
	}{
		{"expired at deadline", proto.LEASE_EXPIRED},
		{"lease view reset during reconnect", proto.LEASE_EXPIRED},
		{"call canceled", "CANCELED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ad := &echo.Adapter{}
			n := newNodeForTest(t, "http://127.0.0.1:1", ad)
			now := time.Unix(100, 0)
			n.cfg.Now = func() time.Time { return now }
			n.applyLease(proto.WSMessage{Op: "grant", Lease: &proto.LeaseWire{
				ID: "L1", Device: "mac1", Resources: []string{"echo"}, RemainingMillis: 1_000, Seq: 1,
			}})
			pause := pausedPrepare{entered: make(chan struct{}), resume: make(chan struct{})}
			n.pipe.stages[1] = pause
			msg := callMsg("c_gate", "L1", `{}`)
			result := make(chan proto.WSMessage, 1)
			go func() { result <- n.handleCall(msg) }()
			awaitGate(t, pause.entered, "prepare after authorize")
			switch tc.name {
			case "expired at deadline":
				now = now.Add(time.Second)
			case "lease view reset during reconnect":
				n.resetLeases()
			case "call canceled":
				n.handleCallCancel(proto.WSMessage{Type: proto.WSCallCancel, LeaseID: msg.LeaseID, DispatchID: msg.DispatchID})
			}
			close(pause.resume)
			got := awaitGate(t, result, "call result")
			if got.Status != proto.CallFailed || !errorCodeMatches(got.Error, tc.code) || ad.Invokes.Load() != 0 {
				t.Fatalf("call = %s %s; invokes = %d; want %s and no upstream", got.Status, got.Error, ad.Invokes.Load(), tc.code)
			}
		})
	}
}

func TestCancelStopsBlockedInputDownload(t *testing.T) {
	for _, reclaim := range []bool{false, true} {
		name, code := "call_cancel", "CANCELED"
		if reclaim {
			name, code = "reclaim", proto.LEASE_EXPIRED
		}
		t.Run(name, func(t *testing.T) {
			requests, aborted := make(chan string, 1), make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-ARU-File-Name", "input.txt")
				w.(http.Flusher).Flush()
				requests <- r.Method + " " + r.URL.Path
				select {
				case <-r.Context().Done():
					close(aborted)
				case <-release:
				}
			}))
			defer srv.Close()
			defer close(release)
			ad := &echo.Adapter{}
			n := newNodeForTest(t, srv.URL, ad)
			grantLease(n, "L1")
			msg := callMsg("c_body", "L1", `{"path":"aru-file:f_blocked"}`)
			result, reclaimed := make(chan proto.WSMessage, 1), make(chan proto.WSMessage, 1)
			go func() { result <- n.handleCall(msg) }()
			if got := awaitGate(t, requests, "actual file request"); got != "GET /v1/node/files/f_blocked" {
				t.Fatalf("file request = %q", got)
			}
			if reclaim {
				go n.runReclaim(proto.WSMessage{LeaseID: "L1", LeaseResources: []string{"echo"}}, func(msg proto.WSMessage) error {
					reclaimed <- msg
					return nil
				})
			} else {
				n.handleCallCancel(proto.WSMessage{Type: proto.WSCallCancel, LeaseID: msg.LeaseID, DispatchID: msg.DispatchID})
			}
			awaitGate(t, aborted, "gateway request context cancellation")
			got := awaitGate(t, result, "call result")
			if got.Status != proto.CallFailed || !errorCodeMatches(got.Error, code) || ad.Invokes.Load() != 0 {
				t.Fatalf("call = %s %s; invokes = %d; want %s and no upstream", got.Status, got.Error, ad.Invokes.Load(), code)
			}
			if reclaim {
				got := awaitGate(t, reclaimed, "reclaim result")
				if got.Status != proto.ReclaimOK {
					t.Fatalf("reclaim = %s %s", got.Status, got.Error)
				}
			}
		})
	}
}

type pausedAuthorize struct {
	authorizeStage
	dispatch        string
	entered, resume chan struct{}
}

func (p pausedAuthorize) run(env *callEnv) error {
	if env.DispatchID == p.dispatch {
		close(p.entered)
		<-p.resume
	}
	return p.authorizeStage.run(env)
}

func TestWebSocketCancelBeforeInflightRegistration(t *testing.T) {
	for _, name := range []string{"call frame first", "cancel frame first"} {
		t.Run(name, func(t *testing.T) {
			ad := &echo.Adapter{}
			n := newNodeForTest(t, "http://127.0.0.1:1", ad)
			grantLease(n, "L1")
			call := callMsg("paused", "L1", `{}`)
			pause := pausedAuthorize{dispatch: call.DispatchID, entered: make(chan struct{}), resume: make(chan struct{})}
			n.pipe.stages[0] = pause
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				_ = n.serve(ctx, conn, func(msg proto.WSMessage) error {
					if msg.Type == proto.WSCallResult {
						return writeWS(conn, msg)
					}
					return nil
				})
			}))
			defer srv.Close()
			conn, _, err := websocket.Dial(ctx, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			resumed := false
			defer func() {
				if !resumed {
					close(pause.resume)
				}
			}()
			write := func(msg proto.WSMessage) {
				t.Helper()
				if err := writeWS(conn, msg); err != nil {
					t.Fatal(err)
				}
			}
			read := func() (msg proto.WSMessage) {
				t.Helper()
				if err := readWS(ctx, conn, &msg); err != nil {
					t.Fatal(err)
				}
				return msg
			}
			stop := proto.WSMessage{Type: proto.WSCallCancel, CallID: call.CallID, DispatchID: call.DispatchID, LeaseID: call.LeaseID, Device: "mac1"}
			if name == "call frame first" {
				write(call)
				awaitGate(t, pause.entered, "call before beginInflight")
				write(stop)
			} else {
				write(stop)
				write(call)
				awaitGate(t, pause.entered, "call following early cancel")
			}
			// Repeated unknown cancellations must not fill the pending registry or close the session.
			unknown := proto.WSMessage{Type: proto.WSCallCancel, DispatchID: "unknown-repeat", LeaseID: call.LeaseID}
			for i := 0; i <= maxPendingCalls; i++ {
				write(unknown)
			}
			// A real reply to the next frame proves the reader has passed call_cancel.
			probe := callMsg("probe", "L1", `{}`)
			write(probe)
			if got := read(); got.DispatchID != probe.DispatchID || got.Status != proto.CallSucceeded {
				t.Fatalf("probe result=%+v", got)
			}
			n.opsMu.Lock()
			_, registered := n.pendingCalls[unknown.DispatchID]
			count := len(n.pendingCalls)
			n.opsMu.Unlock()
			if !registered || count > 2 {
				t.Fatalf("unknown cancellation registry: registered=%v count=%d", registered, count)
			}
			close(pause.resume)
			resumed = true
			if got := read(); got.DispatchID != call.DispatchID || got.Status != proto.CallFailed ||
				!errorCodeMatches(got.Error, "CANCELED") || ad.Invokes.Load() != 1 {
				t.Fatalf("call=%+v invokes=%d, want CANCELED and only probe to reach echo", got, ad.Invokes.Load())
			}
		})
	}
}

func TestLateCancelDoesNotRegisterPendingCall(t *testing.T) {
	n := newNodeForTest(t, "http://127.0.0.1:1", &echo.Adapter{})
	grantLease(n, "L1")
	call := callMsg("completed", "L1", `{}`)
	result := n.handleCall(call) // 注销已完成，刻意停在 outbox 入队之前。
	if result.Status != proto.CallSucceeded {
		t.Fatalf("call did not complete: %+v", result)
	}
	cancel := proto.WSMessage{Type: proto.WSCallCancel, DispatchID: call.DispatchID, LeaseID: call.LeaseID}
	assertNoPending := func(stage string) {
		t.Helper()
		if err := n.handleCallCancel(cancel); err != nil || len(n.pendingCalls) != 0 {
			t.Fatalf("%s: cancel err=%v pending=%v, want no registration", stage, err, n.pendingCalls)
		}
	}
	for i := 0; i < maxPendingCalls+1; i++ {
		assertNoPending("repeated completed cancel")
	}
	n.cacheResult(result)
	assertNoPending("in outbox")
	n.ackCallResult(result.DispatchID)
	n.applyLease(proto.WSMessage{Op: "grant", Lease: &proto.LeaseWire{
		ID: call.LeaseID, Device: "mac1", Resources: []string{"echo"}, RemainingMillis: 60_000, Seq: 1,
	}})
	assertNoPending("after acknowledgment and renewal")
	// 真正早到的取消归属租约；无调用帧时也随租约结束删除。
	early := cancel
	early.DispatchID = "not-yet-delivered"
	if err := n.handleCallCancel(early); err != nil || len(n.pendingCalls) != 1 {
		t.Fatalf("early cancel err=%v pending=%v", err, n.pendingCalls)
	}
	for i := 0; i < maxPendingCalls+1; i++ {
		if err := n.handleCallCancel(early); err != nil || len(n.pendingCalls) != 1 {
			t.Fatalf("repeated early cancel err=%v pending=%v", err, n.pendingCalls)
		}
	}
	n.applyLease(proto.WSMessage{Op: "release", Lease: &proto.LeaseWire{ID: call.LeaseID, Seq: 2}})
	assertNoPending("after lease release")
}

type pausedExecInvoke struct {
	*exec.Adapter
	entered  chan struct{}
	resume   chan struct{}
	canceled chan bool
}

func (p *pausedExecInvoke) Invoke(tool string, params []byte) ([]byte, error) {
	return p.InvokeContext(context.Background(), tool, params)
}

func (p *pausedExecInvoke) InvokeContext(ctx context.Context, tool string, params []byte) ([]byte, error) {
	close(p.entered)
	<-p.resume
	return p.Adapter.InvokeContext(ctx, tool, params)
}

func (p *pausedExecInvoke) CancelCall(dispatchID string) bool {
	found := p.Adapter.CancelCall(dispatchID)
	p.canceled <- found
	return found
}

func TestExecCancelBetweenStartGateAndHandleRegistration(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	ad := &pausedExecInvoke{
		Adapter: exec.New(dir), entered: make(chan struct{}), resume: make(chan struct{}), canceled: make(chan bool, 1),
	}
	n := newExecNodeForTest(t, true, "http://127.0.0.1:1", ad)
	grantExecLease(n, "L1", false)
	params, err := json.Marshal(map[string]any{"argv": []string{"touch", marker}})
	if err != nil {
		t.Fatal(err)
	}
	msg := proto.WSMessage{CallID: "c_gap", DispatchID: "d_gap", LeaseID: "L1", Resource: "exec", Tool: "exec", Params: params}
	result := make(chan proto.WSMessage, 1)
	go func() { result <- n.handleCall(msg) }()
	awaitGate(t, ad.entered, "exec after upstream start gate")
	n.handleCallCancel(proto.WSMessage{Type: proto.WSCallCancel, LeaseID: msg.LeaseID, DispatchID: msg.DispatchID})
	if awaitGate(t, ad.canceled, "adapter CancelCall") {
		t.Error("fixture must exercise cancellation before the handle exists")
	}
	close(ad.resume)
	got := awaitGate(t, result, "exec result")
	if got.Status != proto.CallFailed || !errorCodeMatches(got.Error, "CANCELED") {
		t.Errorf("exec = %s %s; want CANCELED", got.Status, got.Error)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("exec touched the marker despite cancel: stat err=%v", err)
	}
}

// #449 C1：部分回收只封锁本次归还的资源。同一租约下仍持有的资源在回收
// 窗口内继续通过启动闸并真正执行，不再被整份租约的布尔封锁误杀。
func TestPartialReclaimKeepsRetainedResourceStartable(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.inv["echo2"] = h.up
	h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{"echo", "echo2"}, RemainingMillis: 60_000, Seq: 1,
	}})
	entered, release := make(chan struct{}), make(chan struct{})
	h.n.reclaimPause = func(leaseID string) {
		if leaseID != "L1" {
			return
		}
		close(entered)
		<-release
	}
	done := make(chan proto.WSMessage, 1)
	go func() { done <- h.runReclaim("L1", []string{"echo"}, proto.ReclaimRelease) }()
	awaitGate(t, entered, "reclaim pause after registering the scope")
	call := func(callID, resource string) proto.WSMessage {
		return h.n.handleCall(proto.WSMessage{Type: "call", CallID: callID, DispatchID: "d_" + callID,
			LeaseID: "L1", Device: "mac1", Resource: resource, Tool: "evaluate", Params: json.RawMessage(`{"k":"v"}`)})
	}
	if got := call("c_retained", "echo2"); got.Status != proto.CallSucceeded {
		t.Fatalf("retained resource call during partial reclaim = %s %s, want succeeded", got.Status, got.Error)
	}
	if got := h.up.invokedTools(); len(got) != 1 || got[0] != "evaluate" {
		t.Fatalf("upstream tools = %v, want only the retained resource call", got)
	}
	if got := call("c_reclaimed", "echo"); got.Status != proto.CallFailed || !errorCodeMatches(got.Error, proto.LEASE_EXPIRED) {
		t.Fatalf("reclaimed resource call during partial reclaim = %s %s, want LEASE_EXPIRED", got.Status, got.Error)
	}
	if got := h.up.invokedTools(); len(got) != 1 {
		t.Fatalf("reclaimed resource must not reach upstream, tools = %v", got)
	}
	close(release)
	if got := awaitGate(t, done, "partial reclaim result"); got.Status != proto.ReclaimOK {
		t.Fatalf("partial reclaim = %s %s", got.Status, got.Error)
	}
	if scope := h.n.reclaiming["L1"]; scope != nil {
		t.Fatalf("partial reclaim left its scope behind: full=%d resources=%v", scope.full, scope.resources)
	}
}
