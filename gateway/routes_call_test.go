package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestHTTPCallWaitMS(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	peer := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo"})
	handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	body := map[string]any{"call_id": "bounded", "lease_id": handle, "resource": "echo", "tool": "echo", "params": map[string]any{}}
	for _, q := range []string{"-1", "1.5", "", "7&wait_ms=8", "1000000000000000000000"} {
		for _, route := range []struct{ method, path string }{{http.MethodPost, "/v1/calls"}, {http.MethodGet, "/v1/calls/bounded"}} {
			var in any
			if route.method == http.MethodPost {
				in = body
			}
			raw := h.do(t, agent, route.method, route.path+"?wait_ms="+q, in, http.StatusBadRequest)
			var e proto.Error
			if err := json.Unmarshal(raw, &e); err != nil || e.Code != proto.BAD_REQUEST {
				t.Fatalf("wait_ms %q: response=%s err=%v", q, raw, err)
			}
		}
	}
	assert := func(raw []byte, status, result string) {
		t.Helper()
		var out callResponse
		if err := json.Unmarshal(raw, &out); err != nil || out.CallID != "bounded" || out.Status != status || string(out.Result) != result {
			t.Fatalf("response status=%s result bytes=%d decode=%v; want %s and %d bytes", out.Status, len(out.Result), err, status, len(result))
		}
	}
	assert(h.do(t, agent, http.MethodPost, "/v1/calls?wait_ms=20", body, http.StatusOK), proto.CallRunning, "")
	var dispatched proto.WSMessage
	for dispatched.Type != "call" {
		dispatched = peer.readFrame(t, "dispatch")
	}
	assert(h.do(t, agent, http.MethodGet, "/v1/calls/bounded?wait_ms=20", nil, http.StatusOK), proto.CallRunning, "")

	watched := make(chan string, 2)
	h.g.mu.Lock()
	h.g.callWatched = watched
	h.g.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	observed := make(chan []byte, 2)
	go func() {
		observed <- h.do(t, agent, http.MethodGet, "/v1/calls/bounded?wait_ms=20000", nil, http.StatusOK)
	}()
	go func() {
		observed <- h.do(t, agent, http.MethodPost, "/v1/calls?wait_ms=20000", body, http.StatusOK)
	}()
	for range 2 {
		select {
		case got := <-watched:
			if got != dispatched.DispatchID {
				t.Fatalf("watched=%q want %q", got, dispatched.DispatchID)
			}
		case <-ctx.Done():
			t.Fatal("observer did not register")
		}
	}
	peer.send(t, proto.WSMessage{Type: "call_result", DispatchID: dispatched.DispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)})
	for range 2 {
		select {
		case raw := <-observed:
			assert(raw, proto.CallSucceeded, `{"ok":true}`)
		case <-ctx.Done():
			t.Fatal("observer did not wake on result")
		}
	}
	assert(h.do(t, agent, http.MethodGet, "/v1/calls/bounded?wait_ms=20000", nil, http.StatusOK), proto.CallSucceeded, `{"ok":true}`)
	for frame := peer.readFrame(t, "result ack"); frame.Type != "call_result_ack"; frame = peer.readFrame(t, "result ack") {
		if frame.Type == "call" {
			t.Fatal("POST replay dispatched again")
		}
	}
	peer.expectSilence(t, "POST replay must not dispatch again")
}

func TestCallObserversDoNotStealOriginalPartial(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	peer := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo"})
	handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	const path = "/v1/calls"
	const id = "partial-observed"
	body, err := json.Marshal(map[string]any{"call_id": id, "lease_id": handle, "resource": "echo", "tool": "echo", "params": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	watched := make(chan string, 3)
	h.g.mu.Lock()
	h.g.callWatched = watched
	h.g.mu.Unlock()
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	type reply struct {
		body []byte
		err  error
	}
	request := func(ctx context.Context, method, path string, body []byte) <-chan reply {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, h.url+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+agent)
		out := make(chan reply, 1)
		go func() {
			resp, err := h.client.Do(req)
			if err != nil {
				out <- reply{err: err}
				return
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			out <- reply{body: raw, err: err}
		}()
		return out
	}
	original := request(ctx, http.MethodPost, path+"?wait_ms=20000", body)
	var dispatched proto.WSMessage
	for dispatched.Type != "call" {
		dispatched = peer.readFrame(t, "dispatch")
	}
	departedCtx, depart := context.WithCancel(ctx)
	defer depart()
	departed := request(departedCtx, http.MethodGet, path+"/"+id+"?wait_ms=20000", nil)
	observer := request(ctx, http.MethodGet, path+"/"+id+"?wait_ms=20000", nil)
	for range 3 {
		select {
		case got := <-watched:
			if got != dispatched.DispatchID {
				t.Fatalf("watched=%q want %q", got, dispatched.DispatchID)
			}
		case <-ctx.Done():
			t.Fatal("waiter did not register")
		}
	}
	depart()
	if got := <-departed; got.err == nil {
		t.Fatal("canceled observer completed")
	}
	callStatusIs(t, h, agent, id, proto.CallRunning)
	result := `{"data":"` + strings.Repeat("x", proto.ResultFileThreshold) + `"}`
	peer.send(t, proto.WSMessage{Type: "call_result", DispatchID: dispatched.DispatchID, Status: proto.PARTIAL, Result: json.RawMessage(result)})
	for _, tc := range []struct {
		reply <-chan reply
		want  string
	}{{original, result}, {observer, ""}} {
		got := <-tc.reply
		var out callResponse
		if err := json.Unmarshal(got.body, &out); got.err != nil || err != nil || out.CallID != id || out.Status != proto.PARTIAL || string(out.Result) != tc.want {
			t.Fatalf("partial response: status=%s result bytes=%d want=%d decode=%v request=%v", out.Status, len(out.Result), len(tc.want), err, got.err)
		}
	}
}

func runMCPCall(t *testing.T, h *harness, agent, tool string, args map[string]any) callResponse {
	t.Helper()
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n" + string(request) + "\n")
	if err := client.ServeMCP(in, &out, &client.Env{Gateway: h.url, Token: agent, Stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	for dec.More() {
		var rpc struct {
			ID     int `json:"id"`
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		if err := dec.Decode(&rpc); err != nil {
			t.Fatal(err)
		}
		if rpc.ID == 2 {
			if rpc.Result.IsError || len(rpc.Result.Content) != 1 {
				t.Fatalf("MCP %s response=%+v", tool, rpc.Result)
			}
			var result callResponse
			if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &result); err != nil {
				t.Fatal(err)
			}
			return result
		}
	}
	t.Fatalf("MCP %s did not produce a tool response", tool)
	return callResponse{}
}

func TestMCPDeviceCallWaitsInGateway(t *testing.T) {
	h := startGateway(t)
	peer := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo"})
	agent := h.createAgent(t, "mac1:echo")
	handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	watched := make(chan string, 1)
	h.g.mu.Lock()
	h.g.callWatched = watched
	h.g.mu.Unlock()
	result := make(chan callResponse, 1)
	go func() {
		result <- runMCPCall(t, h, agent, "device_call", map[string]any{"call_id": "mcp-short", "lease": handle,
			"tool": "echo", "resource": "echo", "params": map[string]any{}})
	}()
	var call proto.WSMessage
	for call.Type != "call" {
		call = peer.readFrame(t, "MCP dispatch")
	}
	select {
	case registered := <-watched:
		if registered != call.DispatchID {
			t.Fatalf("registered=%s dispatch=%s", registered, call.DispatchID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("MCP POST did not register a gateway waiter")
	}
	peer.send(t, proto.WSMessage{Type: "call_result", DispatchID: call.DispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)})
	select {
	case out := <-result:
		if out.CallID != "mcp-short" || out.Status != proto.CallSucceeded || string(out.Result) != `{"ok":true}` {
			t.Fatalf("MCP call=%+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("MCP POST did not wake on the result")
	}
}

func TestMCPExecDispatchHoldsLease(t *testing.T) {
	for _, mode := range []string{"hard cap", "release", "revoke"} {
		t.Run(mode, func(t *testing.T) {
			clock := newStepClock()
			h := startGatewayClock(t, clock)
			h.g.stopSweeper()
			nodeToken := h.addDevice(t, "mac1")
			peer := dialFakeNode(t, h, "mac1", nodeToken, map[string]string{"exec": "exec", "desktop:agent-desktop": "agentdevice"})
			agent := h.createAgentWithCaps(t, "exec", "mac1:exec", "mac1:desktop:agent-desktop")
			acquire := map[string]any{"device": "mac1", "resources": []string{"exec", "desktop:agent-desktop"}}
			if mode == "hard cap" {
				acquire["ttl_seconds"] = int64((lease.HardCap - time.Minute) / time.Second)
			}
			handle := leaseIDFrom(t, acquireBody(t, h, agent, acquire, http.StatusOK))
			leaseID := leaseRawID(handle)
			original, err := h.g.getLease(leaseID)
			if err != nil {
				t.Fatal(err)
			}
			peer.readFrame(t, "acquire grant")
			if mode == "hard cap" {
				clock.Add(lease.HardCap - lease.DefaultTTL)
			}
			const id = "mcp-exec-long"
			const processTimeout = 25 * time.Minute
			out := runMCPCall(t, h, agent, "device_exec", map[string]any{"call_id": id, "lease": handle,
				"argv": []string{"sleep", "1000"}, "timeout": processTimeout.String()})
			if out.CallID != id || out.Status != proto.CallRunning {
				t.Fatalf("MCP async result=%+v", out)
			}
			want := clock.Now().Add(processTimeout + proto.FileFetchTimeout + proto.CallCompletionGrace)
			if cap := original.CreatedAt.Add(lease.HardCap); want.After(cap) {
				want = cap
			}
			update := peer.readFrame(t, "in-flight lease grant")
			if update.Type != proto.WSLeaseUpdate || update.Op != "grant" || update.Lease == nil || update.Lease.ID != leaseID ||
				update.Lease.RemainingSeconds != int64(want.Sub(clock.Now())/time.Second) {
				t.Fatalf("lease grant=%+v lease=%+v want expiry=%s", update, update.Lease, want)
			}
			call := peer.readFrame(t, "exec dispatch")
			var params struct {
				TimeoutSeconds int64 `json:"timeout_seconds"`
			}
			if err := json.Unmarshal(call.Params, &params); err != nil || call.Type != "call" || call.CallID != id ||
				params.TimeoutSeconds != int64(processTimeout/time.Second) {
				t.Fatalf("exec frame: type=%s call_id=%s timeout=%d err=%v", call.Type, call.CallID, params.TimeoutSeconds, err)
			}
			// A holder renewal cannot shorten the lease underneath the running call.
			h.do(t, agent, http.MethodPost, "/v1/leases/renew", map[string]any{"lease_id": handle, "ttl_seconds": 60}, http.StatusOK)
			renew := peer.readFrame(t, "holder renew grant")
			if renew.Lease == nil || renew.Lease.RemainingSeconds != update.Lease.RemainingSeconds {
				t.Fatalf("renew shortened an in-flight grant: %+v", renew.Lease)
			}
			clock.Add(original.ExpiresAt.Sub(clock.Now()) + time.Second)
			h.g.sweepExpiredNow()
			stored, err := h.g.getLease(leaseID)
			if err != nil || stored.ReclaimPendingAt != nil || stored.ReleasedAt != nil || !stored.ExpiresAt.Equal(want) {
				t.Fatalf("in-flight lease lost after initial TTL: lease=%+v err=%v", stored, err)
			}
			callStatusIs(t, h, agent, id, proto.CallRunning)
			switch mode {
			case "hard cap":
				clock.Add(want.Sub(clock.Now()) + time.Second)
				h.g.sweepExpiredNow()
			case "release":
				h.do(t, agent, http.MethodPost, "/v1/leases/release", map[string]any{"lease_id": handle}, http.StatusOK)
			case "revoke":
				h.do(t, h.admin, http.MethodPost, "/v1/admin/leases/revoke", map[string]any{"lease_id": leaseID}, http.StatusOK)
			}
			if mode != "revoke" {
				release := peer.readFrame(t, fmt.Sprintf("lease %s", mode))
				if release.Type != proto.WSLeaseUpdate || release.Op != "release" {
					t.Fatalf("lease %s failed to release: %+v", mode, release)
				}
			}
			if reclaim := peer.readFrame(t, "lease reclaim"); reclaim.Type != proto.WSReclaim || reclaim.LeaseID != leaseID {
				t.Fatalf("lease %s failed to dispatch reclaim: %+v", mode, reclaim)
			}
		})
	}
}
