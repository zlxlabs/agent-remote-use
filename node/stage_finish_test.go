package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type desktopScreenshotOutput struct {
	Path string
}

func (a *desktopScreenshotOutput) Invoke(_ string, _ []byte) ([]byte, error) {
	data, err := json.Marshal(map[string]any{
		"command": "screenshot",
		"data": map[string]any{
			"format":       "png",
			"height":       1,
			"path":         a.Path,
			"scale_factor": 1,
			"width":        1,
		},
		"ok":      true,
		"version": "1.0.2",
	})
	return data, err
}

func (*desktopScreenshotOutput) Decl() proto.AdapterDecl {
	return proto.AdapterDecl{
		Name:     "desktop",
		Resource: "desktop:agent-desktop",
		Actions: []proto.ActionDecl{{
			Name:       "screenshot",
			Capability: "ui",
			FileFields: proto.FileFieldDecl{Output: []string{"path"}},
		}},
	}
}

func TestFinishUploadsPathUnderDataAndReplacesIt(t *testing.T) {
	fg := newFakeGateway(t)
	content := []byte("synthetic screenshot bytes")
	path := filepath.Join(t.TempDir(), "synthetic.png")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := &desktopScreenshotOutput{Path: path}
	n, err := New(Config{
		GatewayURL: fg.srv.URL,
		Token:      "node-token",
		Device:     "mac1",
		DataDir:    t.TempDir(),
		Adapters:   map[string]Invoker{"desktop:agent-desktop": adapter},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.leases["L1"] = &leaseEntry{wire: proto.LeaseWire{ID: "L1", Device: "mac1", Resources: []string{"desktop:agent-desktop"}}}
	n.mu.Unlock()

	resp := n.handleCall(proto.WSMessage{
		Type: "call", CallID: "c_screenshot", DispatchID: "d_screenshot",
		LeaseID: "L1", Device: "mac1", Resource: "desktop:agent-desktop", Tool: "screenshot",
		Params: json.RawMessage(`{"window-id":"synthetic-window"}`),
	})
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("status=%s error=%s result=%s", resp.Status, resp.Error, resp.Result)
	}
	var result struct {
		Data struct {
			Path string `json:"path"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err, string(resp.Result))
	}
	if result.Data.Path != "f_art_1" {
		t.Fatalf("result data.path = %q, want uploaded file ID f_art_1", result.Data.Path)
	}
	fg.mu.Lock()
	artifacts := append([]artifactReq(nil), fg.artifacts...)
	fg.mu.Unlock()
	if len(artifacts) != 1 || string(artifacts[0].body) != string(content) {
		t.Fatalf("uploaded artifact = %+v, want screenshot bytes %q", artifacts, content)
	}
}
