package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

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
