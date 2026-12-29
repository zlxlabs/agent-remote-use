package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	desktopdecl "github.com/zlxlabs/agent-remote-use/adapter/desktop/decl"
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// tapNodeWS forwards both directions unchanged and retains the actual matching
// producer payload so the tests exercise both JSON codec and receiving side.
func tapNodeWS(t *testing.T, h *harness, downType, upType string, samples int) (string, <-chan []byte, <-chan []byte) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	down, reports := make(chan []byte, samples), make(chan []byte, samples)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer peer.CloseNow()
		up, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.url, "http")+r.URL.Path, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {r.Header.Get("Authorization")}},
		})
		if err != nil {
			t.Error(err)
			return
		}
		defer up.CloseNow()
		pump := func(src, dest *websocket.Conn, messageType string, frames chan<- []byte) {
			remaining := samples
			defer src.CloseNow()
			defer dest.CloseNow()
			for {
				kind, data, err := src.Read(ctx)
				if err != nil {
					return
				}
				if messageType != "" && remaining > 0 {
					var envelope struct{ Type string }
					if err := json.Unmarshal(data, &envelope); err != nil {
						t.Error(err)
						return
					}
					if envelope.Type == messageType {
						frames <- data
						remaining--
					}
				}
				if err := dest.Write(ctx, kind, data); err != nil {
					return
				}
			}
		}
		var wg sync.WaitGroup
		wg.Go(func() { pump(up, peer, downType, down) })
		pump(peer, up, upType, reports)
		wg.Wait()
	}))
	t.Cleanup(func() { cancel(); server.Close() })
	return server.URL, down, reports
}

func runContractNode(t *testing.T, cfg node.Config) func() {
	t.Helper()
	connected := make(chan struct{}, 1)
	cfg.Connected = connected
	n, err := node.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- n.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case <-result:
		case <-time.After(5 * time.Second):
			t.Error("node did not stop")
		}
	})
	t.Cleanup(stop)
	select {
	case <-connected:
	case err := <-result:
		result <- err
		t.Fatalf("node stopped before WS hello: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("node did not complete WS hello")
	}
	return stop
}

func readContractFrame(t *testing.T, wire <-chan []byte) proto.WSMessage {
	t.Helper()
	select {
	case data := <-wire:
		var frame proto.WSMessage
		if err := json.Unmarshal(data, &frame); err != nil {
			t.Fatalf("actual WS frame %s: %v", data, err)
		}
		return frame
	case <-time.After(5 * time.Second):
		t.Fatal("missing actual WS frame")
		return proto.WSMessage{}
	}
}

func TestSubsecondLeasePushFloorsOnWire(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	localClock := newStepClock()
	localClock.Add(24 * time.Hour)
	url, wire, results := tapNodeWS(t, h, proto.WSLeaseUpdate, proto.WSCallResult, 6)
	runContractNode(t, node.Config{GatewayURL: url, Device: "mac1", Token: h.addDevice(t, "mac1"), DataDir: t.TempDir(), EnableEcho: true, Now: localClock.Now})
	agent := h.createAgent(t, "mac1:echo")
	id := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resource": "echo", "ttl_seconds": 60,
	}, http.StatusOK))
	initial := readContractFrame(t, wire)
	if initial.Lease == nil || initial.Lease.RemainingSeconds != 60 || initial.Lease.RemainingMillis != 60_000 {
		t.Fatalf("initial lease=%+v, want 60s / 60000ms", initial.Lease)
	}
	clock.Add(60*time.Second - 500*time.Millisecond)
	h.g.mu.Lock()
	sess := h.g.conns["mac1"]
	h.g.mu.Unlock()
	h.g.pushLeaseTo(sess, leaseRawID(id))
	frame := readContractFrame(t, wire)
	if frame.Op != "grant" || frame.Lease == nil || frame.Lease.ID != leaseRawID(id) || frame.Lease.RemainingMillis != 500 || frame.Lease.RemainingSeconds != 0 {
		t.Fatalf("actual subsecond lease update: op=%s lease=%+v, want 500ms / 0s", frame.Op, frame.Lease)
	}
	// Write the delayed dispatch on the real session without going through
	// HTTP admission, which renews and pushes the lease before every call.
	call := func(callID string) proto.WSMessage {
		t.Helper()
		if err := sess.write(proto.WSMessage{Type: "call", CallID: callID, DispatchID: "d_" + callID,
			LeaseID: leaseRawID(id), Resource: "echo", Tool: "echo", Params: json.RawMessage(`{"message":"hello"}`),
		}); err != nil {
			t.Fatal(err)
		}
		result := readContractFrame(t, results)
		if result.DispatchID != "d_"+callID {
			t.Fatalf("result is for another dispatch: %+v", result)
		}
		return result
	}
	// Wait for the node reader to apply the 500ms lease update before advancing
	// localClock; otherwise applyLease can race with Add and anchor to the later time.
	if got := call("c_subsecond_anchor"); got.Status != proto.CallSucceeded {
		t.Fatalf("call right after 500ms grant: %+v", got)
	}
	localClock.Add(499 * time.Millisecond)
	if got := call("c_subsecond_before"); got.Status != proto.CallSucceeded {
		t.Fatalf("call before node 500ms expiry: %+v", got)
	}
	// Keep the gateway clock fixed so only the node can reject the next dispatch
	// at 500ms (well before the old rounded-up 1s deadline).
	localClock.Add(time.Millisecond)
	if got := call("c_subsecond_after"); got.Status != proto.CallFailed || !strings.HasPrefix(got.Error, proto.LEASE_EXPIRED) {
		t.Fatalf("call after node 500ms expiry: %+v", got)
	}
	// Sub-millisecond remainder floors down to 49ms (never rounds up).
	clock.Add(450*time.Millisecond + 500*time.Microsecond)
	h.g.pushLeaseTo(sess, leaseRawID(id))
	subms := readContractFrame(t, wire)
	if subms.Op != "grant" || subms.Lease == nil || subms.Lease.ID != leaseRawID(id) || subms.Lease.RemainingMillis != 49 || subms.Lease.RemainingSeconds != 0 {
		t.Fatalf("actual sub-millisecond lease update: op=%s lease=%+v, want 49ms / 0s", subms.Op, subms.Lease)
	}
	if got := call("c_subms_anchor"); got.Status != proto.CallSucceeded {
		t.Fatalf("call right after 49ms grant: %+v", got)
	}
	localClock.Add(48 * time.Millisecond)
	if got := call("c_subms_before"); got.Status != proto.CallSucceeded {
		t.Fatalf("call before node 49ms expiry: %+v", got)
	}
	localClock.Add(time.Millisecond)
	if got := call("c_subms_after"); got.Status != proto.CallFailed || !strings.HasPrefix(got.Error, proto.LEASE_EXPIRED) {
		t.Fatalf("call after node 49ms expiry: %+v", got)
	}
}

type offlineWebBridgeTransport struct {
	online  atomic.Bool
	command chan struct{ Action, Session string }
}

func (p *offlineWebBridgeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.Path {
	case "/status":
		body = fmt.Sprintf(`{"running":true,"extension_connected":%t}`, p.online.Load())
	case "/command":
		var call struct{ Action, Session string }
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			return nil, err
		}
		select {
		case p.command <- call:
		default:
			return nil, fmt.Errorf("unexpected additional WebBridge command")
		}
		body = `{"ok":true,"data":{"workId":"work-test"}}`
	default:
		return nil, fmt.Errorf("unexpected upstream path %q", req.URL.Path)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

func TestOfflineWebBridgeQuarantineDoesNotBlockDesktopAfterGatewayRestart(t *testing.T) {
	dir := t.TempDir()
	admin := cloneGatewayTemplate(t, dir)
	h := startGatewayAt(t, dir)
	h.admin = admin
	token := h.addDevice(t, "mac1")
	data := t.TempDir()
	transport := &offlineWebBridgeTransport{command: make(chan struct{ Action, Session string }, 2)}
	transport.online.Store(true)
	a, err := webbridge.New(webbridge.Config{DataDir: data, Client: &http.Client{Transport: transport},
		Profile: webbridge.Profile{Name: "work", Command: "/bin/sh", Args: []string{"-c", "exec sleep 60", "upstream", "--addr", "127.0.0.1:{port}"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	slot := webbridge.OpenSlots(a)[0]
	browser := slot.Resource()
	url, _, wire := tapNodeWS(t, h, "", proto.WSReclaimResult, 1)
	stop := runContractNode(t, node.Config{GatewayURL: url, Device: "mac1", Token: token, DataDir: data,
		Adapters: map[string]node.Invoker{browser: slot, lease.ResourceDesktop: &e2eHealInvoker{decl: desktopdecl.Declaration}},
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		var state string
		err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = 'mac1' AND resource = ?`, browser).Scan(&state)
		if a.Health() == nil && err == sql.ErrNoRows {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("browser did not become ready: state=%s err=%v", state, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	agent := h.createAgent(t, "mac1:"+browser, "mac1:"+lease.ResourceDesktop)
	id := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": browser}, http.StatusOK))
	body := h.do(t, agent, http.MethodPost, "/v1/calls", callBody("c_offline_browser", id, browser, "list_tabs", json.RawMessage(`{}`)), http.StatusOK)
	var call proto.WSMessage
	if err := json.Unmarshal(body, &call); err != nil || call.Status != proto.CallSucceeded {
		t.Fatalf("browser call did not finish: %s err=%v", body, err)
	}
	select {
	case upstream := <-transport.command:
		if upstream.Action != "list_tabs" || upstream.Session != leaseRawID(id)+":work" {
			t.Fatalf("actual WebBridge command=%+v", upstream)
		}
	default:
		t.Fatal("expected an actual WebBridge command before taking the extension offline")
	}
	transport.online.Store(false)
	h.do(t, agent, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": id}, http.StatusOK)
	frame := readContractFrame(t, wire)
	if len(frame.ResourceVerdicts) != 1 || frame.LeaseID != leaseRawID(id) || len(frame.ReclaimStuckCalls) != 0 {
		t.Fatalf("actual reclaim result=%+v", frame)
	}
	v := frame.ResourceVerdicts[0]
	if v.Clean != proto.CleanUnknown || v.FailedStep != proto.ReclaimStepAdapterCleanup || v.ActorPossible == nil || *v.ActorPossible {
		t.Fatalf("expected explicit actor_possible=false on the wire: %+v", v)
	}
	select {
	case upstream := <-transport.command:
		t.Fatalf("unexpected command after probe reported offline: %+v", upstream)
	default:
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		var actor bool
		err := h.g.db.QueryRow(`SELECT actor_possible FROM resource_states WHERE device = 'mac1' AND resource = ? AND state = 'quarantined' AND lease_id = ?`, browser, leaseRawID(id)).Scan(&actor)
		if err == nil && !actor {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not persist the quarantine scope: actor=%t err=%v", actor, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertOccupancy(t, h.g.db, leaseRawID(id), browser, false, true)
	stop()
	closeGateway(t, h)
	reopened := startGatewayAt(t, dir)
	_ = dialFakeNode(t, reopened, "mac1", token, map[string]string{browser: "webbridge", lease.ResourceDesktop: "desktop"})
	if got := acquireBody(t, reopened, agent, map[string]any{"device": "mac1", "resource": browser}, http.StatusServiceUnavailable); errCode(t, got) != proto.DEVICE_UNAVAILABLE || !strings.Contains(string(got), "quarantined") {
		t.Fatalf("reopened gateway must still quarantine browser: %s", got)
	}
	acquireBody(t, reopened, agent, map[string]any{"device": "mac1", "resource": lease.ResourceDesktop}, http.StatusOK)
	assertOccupancy(t, reopened.g.db, leaseRawID(id), browser, false, true)
}
