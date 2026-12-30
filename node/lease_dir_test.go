//go:build linux

package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestReclaimRemovesScreenshotLeaseDirWithoutDataDir(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	t.Setenv("TMPDIR", tmp)
	// The screenshot invocation/reply shape is the same as the repository's
	// agent-desktop 1.0.2 binary fixture in cmd/aru/desktop_e2e_test.go.
	const script = `#!/bin/sh
set -eu
if [ "$#" = 1 ] && [ "$1" = list-windows ]; then
  printf '%s\n' '{"data":[{"id":"1","accessible":true}]}'
  exit 0
fi
[ "$#" = 6 ] && [ "$1" = screenshot ] && [ "$2" = --window-id ] &&
  [ "$3" = 1 ] && [ "$4" = --session ] && [ "$5" = L1 ] || exit 1
printf '%s\0' "$@" > "$TMPDIR/argv.bin"
printf '%s' 'SYNTHETIC-PNG-BYTES' > "$6"
printf '{"command":"screenshot","data":{"format":"png","height":1,"path":"%s","scale_factor":1,"width":1},"ok":true,"version":"1.0.2"}\n' "$6"
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	fg := newFakeGateway(t)
	n, err := New(Config{
		GatewayURL: fg.srv.URL, Token: "node-token", Device: "mac1",
		Adapters: map[string]Invoker{lease.ResourceDesktop: desktop.New(desktop.Config{Bin: bin})},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{lease.ResourceDesktop}, RemainingMillis: 60_000, Seq: 1,
	}})
	result := n.handleCall(proto.WSMessage{
		Type: "call", CallID: "c_screenshot", DispatchID: "d_screenshot", LeaseID: "L1",
		Resource: lease.ResourceDesktop, Tool: "screenshot", Params: json.RawMessage(`{"window-id":"1"}`),
	})
	if result.Status != proto.CallSucceeded {
		t.Fatalf("no-data-dir screenshot failed: %s", result.Error)
	}
	b, err := os.ReadFile(filepath.Join(tmp, "argv.bin"))
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	dir := filepath.Join(tmp, "leases", "L1")
	if len(argv) != 6 || !slices.Equal(argv[:5], []string{"screenshot", "--window-id", "1", "--session", "L1"}) ||
		filepath.Dir(argv[5]) != dir || filepath.Ext(argv[5]) != ".png" {
		t.Fatalf("actual desktop argv=%q, want screenshot output under %s", argv, dir)
	}
	if file, err := os.ReadFile(argv[5]); err != nil || string(file) != "SYNTHETIC-PNG-BYTES" {
		t.Fatalf("screenshot was not produced at its argv path: %v", err)
	}
	sibling := filepath.Join(tmp, "leases", "L2")
	if err := os.Mkdir(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	var got proto.WSMessage
	n.runReclaim(proto.WSMessage{LeaseID: "L1", LeaseResources: []string{lease.ResourceDesktop}}, func(m proto.WSMessage) error {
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

func TestReclaimWithoutDataDirRejectsEscapingLeaseRoot(t *testing.T) {
	tmp, outside := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	target := filepath.Join(outside, "L1")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tmp, "leases")); err != nil {
		t.Fatal(err)
	}
	h := newNodeHarness(t, "")
	h.grant("L1", "echo", 60, 1)
	got := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if got.Status != proto.ReclaimQuarantine || len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].FailedStep != proto.ReclaimStepLeaseDir {
		t.Fatalf("reclaim should quarantine an escaping temporary lease directory: %+v", got)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("path outside TMPDIR was affected: %v", err)
	}
}
