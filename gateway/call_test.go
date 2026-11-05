package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func timedCall(gw, tok, lease, resource string, params json.RawMessage) []byte {
	b, _ := json.Marshal(map[string]any{"call_id": "c_shared", "lease_id": lease, "resource": resource, "tool": "echo", "params": params})
	req, _ := http.NewRequest(http.MethodPost, gw+"/v1/calls", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return []byte(err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return raw
}

type holdInv struct{ rel chan struct{} }

func (h *holdInv) Invoke(tool string, params []byte) ([]byte, error) {
	<-h.rel
	b := append([]byte(`{"tool":"`+tool+`","params":`), params...)
	return append(b, '}'), nil
}

func TestCallIDReplayAndConflict(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t)
	nodeTok := h.addDevice(t, "mac1")
	ad := &echo.Adapter{}
	connected := make(chan struct{}, 4)
	n, err := node.New(node.Config{
		GatewayURL: h.url,
		Token:      nodeTok,
		Device:     "mac1",
		Adapters:   map[string]node.Invoker{"echo": ad},
		Connected:  connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("node did not connect")
	}

	raw := h.do(t, agent, "POST", "/v1/leases", map[string]string{"device": "mac1", "resource": "echo"}, http.StatusOK)
	var leaseOut struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal(raw, &leaseOut); err != nil {
		t.Fatal(err)
	}
	params := json.RawMessage(`{"message":"hello-aru"}`)
	callBody := map[string]any{
		"call_id":  "c_replay",
		"lease_id": leaseOut.LeaseID,
		"resource": "echo",
		"tool":     "echo",
		"params":   params,
	}
	first := h.do(t, agent, "POST", "/v1/calls", callBody, http.StatusOK)
	var callOut struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(first, &callOut); err != nil {
		t.Fatal(err)
	}
	if callOut.Status != proto.CallSucceeded {
		t.Fatalf("status=%s body=%s", callOut.Status, first)
	}
	if !bytes.Contains(callOut.Result, []byte(`"hello-aru"`)) {
		t.Fatalf("result=%s", callOut.Result)
	}
	if ad.Invokes.Load() != 1 {
		t.Fatalf("invokes=%d", ad.Invokes.Load())
	}
	if ad.LastTool != "echo" || !bytes.Equal(ad.LastParams, params) {
		t.Fatalf("adapter got tool=%q params=%s", ad.LastTool, ad.LastParams)
	}

	second := h.do(t, agent, "POST", "/v1/calls", callBody, http.StatusOK)
	if !bytes.Equal(bytes.TrimSpace(first), bytes.TrimSpace(second)) {
		t.Fatalf("replay mismatch first=%s second=%s", first, second)
	}
	if ad.Invokes.Load() != 1 {
		t.Fatalf("replay invoked adapter again: %d", ad.Invokes.Load())
	}

	conflict := map[string]any{
		"call_id":  "c_replay",
		"lease_id": leaseOut.LeaseID,
		"resource": "echo",
		"tool":     "echo",
		"params":   json.RawMessage(`{"message":"other"}`),
	}
	raw = h.do(t, agent, "POST", "/v1/calls", conflict, http.StatusConflict)
	var pe proto.Error
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatal(err)
	}
	if pe.Code != proto.CALL_ID_CONFLICT {
		t.Fatalf("want CALL_ID_CONFLICT got %s body=%s", pe.Code, raw)
	}
	if ad.Invokes.Load() != 1 {
		t.Fatalf("conflict invoked adapter: %d", ad.Invokes.Load())
	}
}

func TestCallIDIsolatedAcrossTokens(t *testing.T) {
	h := startGateway(t)
	a1, a2 := h.createAgent(t), h.createAgent(t)
	nodeTok := h.addDevice(t, "mac1")
	h.g.decls = append(h.g.decls, proto.AdapterDecl{Name: "echo", Resource: "echo2", Actions: []proto.ActionDecl{{Name: "echo"}}})
	hold := &holdInv{rel: make(chan struct{})}
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{GatewayURL: h.url, Token: nodeTok, Device: "mac1", Adapters: map[string]node.Invoker{"echo": hold, "echo2": hold}, Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("connect")
	}
	h.g.mu.Lock()
	watched := make(chan string, 4)
	h.g.conns["mac1"].watched = watched
	h.g.mu.Unlock()
	parseLease := func(raw []byte) string {
		var o struct {
			ID string `json:"lease_id"`
		}
		_ = json.Unmarshal(raw, &o)
		return o.ID
	}
	l1 := parseLease(h.do(t, a1, "POST", "/v1/leases", map[string]string{"device": "mac1", "resource": "echo"}, 200))
	l2 := parseLease(h.do(t, a2, "POST", "/v1/leases", map[string]string{"device": "mac1", "resource": "echo2"}, 200))
	id1, _ := h.g.lookupToken(a1)
	id2, _ := h.g.lookupToken(a2)
	p1, p2 := json.RawMessage(`{"message":"alpha"}`), json.RawMessage(`{"message":"beta"}`)
	var wg sync.WaitGroup
	wg.Add(2)
	got := [2][]byte{}
	go func() { defer wg.Done(); got[0] = timedCall(h.url, a1, l1, "echo", p1) }()
	go func() { defer wg.Done(); got[1] = timedCall(h.url, a2, l2, "echo2", p2) }()
	for i := 0; i < 2; i++ {
		select {
		case <-watched:
		case <-time.After(10 * time.Second):
			t.Fatal("watch")
		}
	}
	close(hold.rel)
	wg.Wait()
	if !bytes.Contains(got[0], []byte("alpha")) || bytes.Contains(got[0], []byte("beta")) {
		t.Fatalf("t1 %s", got[0])
	}
	if !bytes.Contains(got[1], []byte("beta")) || bytes.Contains(got[1], []byte("alpha")) {
		t.Fatalf("t2 %s", got[1])
	}
	r1, _ := h.g.getCall(id1.tokenID, "c_shared")
	r2, _ := h.g.getCall(id2.tokenID, "c_shared")
	if r1 == nil || r2 == nil || r1.Params != string(p1) || r2.Params != string(p2) || !bytes.Contains([]byte(r1.Result.String), []byte("alpha")) || !bytes.Contains([]byte(r2.Result.String), []byte("beta")) {
		t.Fatalf("sqlite %+v %+v", r1, r2)
	}
}
