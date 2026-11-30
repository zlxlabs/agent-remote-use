//go:build !windows

package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestReclaimRemovesExecLeaseDirWithoutDataDir(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", AllowExec: true})
	if err != nil {
		t.Fatal(err)
	}
	grantExecLease(n, "L1", false)
	result := n.handleCall(proto.WSMessage{
		Type: proto.WSCall, CallID: "c_exec", DispatchID: "d_exec", LeaseID: "L1",
		Resource: execResource, Tool: "exec", Params: json.RawMessage(`{"argv":["true"]}`),
	})
	if result.Status != proto.CallSucceeded {
		t.Fatalf("no-data-dir exec failed: %+v", result)
	}
	dir := filepath.Join(work, "leases", "L1")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("exec did not create the relative lease directory: %v", err)
	}
	sibling := filepath.Join(work, "leases", "L2")
	if err := os.Mkdir(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	var got proto.WSMessage
	n.runReclaim(proto.WSMessage{LeaseID: "L1", LeaseResources: []string{execResource}}, func(m proto.WSMessage) error {
		got = m
		return nil
	})
	if got.Status != proto.ReclaimOK || len(got.FailedResources) != 0 {
		t.Fatalf("reclaim failed: %+v", got)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("reclaimed lease directory still present or could not be checked: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Errorf("other lease directory was affected: %v", err)
	}
}
