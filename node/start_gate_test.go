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
				ID: "L1", Device: "mac1", Resources: []string{"echo"}, RemainingSeconds: 1,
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
