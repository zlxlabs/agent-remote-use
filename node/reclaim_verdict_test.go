package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestReclaimVerdictHealthFailIsProvenNotFailed(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.up.healthErr = proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read")
	h.grant("L1", "echo", 60, 1)
	if err := os.MkdirAll(filepath.Join(dir, "leases", "L1"), 0o700); err != nil {
		t.Fatal(err)
	}
	res := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if res.Status != proto.ReclaimOK {
		t.Fatalf("status=%s err=%s want ok", res.Status, res.Error)
	}
	if len(res.ResourceVerdicts) != 1 {
		t.Fatalf("verdicts=%v", res.ResourceVerdicts)
	}
	v := res.ResourceVerdicts[0]
	if v.Resource != "echo" || v.Clean != proto.CleanProven || v.Ready || v.FailedStep != proto.ReclaimStepHealth {
		t.Fatalf("verdict=%+v want proven/health/not ready", v)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"resource_verdicts"`) || !strings.Contains(string(raw), `"clean":"proven"`) {
		t.Fatalf("producer JSON missing verdicts: %s", raw)
	}
	if !strings.Contains(string(raw), `"failed_step":"health"`) {
		t.Fatalf("producer JSON missing health failed_step: %s", raw)
	}
}

func TestReclaimVerdictCleanupFailIsUnknown(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.up.mu.Lock()
	h.up.cleanupErrors = map[string]error{"echo": errors.New("cleanup failed")}
	h.up.mu.Unlock()
	h.grant("L1", "echo", 60, 1)
	if err := os.MkdirAll(filepath.Join(dir, "leases", "L1"), 0o700); err != nil {
		t.Fatal(err)
	}
	res := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if len(res.ResourceVerdicts) != 1 {
		t.Fatalf("verdicts=%v", res.ResourceVerdicts)
	}
	v := res.ResourceVerdicts[0]
	if v.Clean != proto.CleanUnknown || v.FailedStep != proto.ReclaimStepAdapterCleanup {
		t.Fatalf("verdict=%+v want unknown/adapter_cleanup", v)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"failed_step":"adapter_cleanup"`) {
		t.Fatalf("producer JSON missing adapter_cleanup: %s", raw)
	}
}

func TestStatusMessageCarriesResourceReadiness(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.up.healthErr = proto.NewError(proto.TOOL_UNAVAILABLE, "daemon down")
	msg := h.n.statusMessage()
	if msg.Type != proto.WSDeviceStatus {
		t.Fatalf("type=%s", msg.Type)
	}
	if msg.BootID == "" {
		t.Fatal("status missing boot_id")
	}
	found := false
	for _, item := range msg.ResourceReadiness {
		if item.Resource == "echo" {
			found = true
			if item.Ready || item.Seq == 0 || !strings.Contains(item.Reason, "daemon down") {
				t.Fatalf("readiness=%+v want unready with seq and reason", item)
			}
		}
	}
	if !found {
		t.Fatalf("status missing echo readiness: %+v", msg.ResourceReadiness)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"resource_readiness"`) {
		t.Fatalf("status JSON missing resource_readiness: %s", raw)
	}
}
