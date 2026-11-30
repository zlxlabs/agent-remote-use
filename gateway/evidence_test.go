package gateway

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestEvidenceExportFailsWhenArtifactMissing(t *testing.T) {
	h := fileFixture(t)
	content := []byte("evidence-bytes")
	put := putFileOK(t, h.harness, h.agent, h.lease, "note.txt", content)
	_, raw := h.doRaw(t, h.agent, "GET", "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	members := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		members[hdr.Name] = b
	}
	var rec struct {
		Files []struct {
			FileID string `json:"file_id"`
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(members["evidence.json"], &rec); err != nil {
		t.Fatal(err)
	}
	got := members["files/"+put.FileID+"/"+put.Name]
	sum := sha256.Sum256(got)
	if len(rec.Files) != 1 || rec.Files[0].FileID != put.FileID || rec.Files[0].SHA256 != put.SHA256 || !bytes.Equal(got, content) || hex.EncodeToString(sum[:]) != rec.Files[0].SHA256 {
		t.Fatalf("tar/manifest mismatch files=%+v put=%+v", rec.Files, put)
	}
	if err := os.Remove(filepath.Join(h.dir, "files", put.FileID)); err != nil {
		t.Fatal(err)
	}
	_, raw = h.doRaw(t, h.agent, "GET", "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusBadRequest)
	if !bytes.Contains(raw, []byte(proto.EVIDENCE_INCOMPLETE)) {
		t.Fatalf("missing artifact want EVIDENCE_INCOMPLETE, got %s", raw)
	}
}

func evidenceJSONFromTar(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == "evidence.json" {
			var record map[string]json.RawMessage
			if err := json.Unmarshal(body, &record); err != nil {
				t.Fatal(err)
			}
			return record
		}
	}
	t.Fatal("evidence.json missing from export")
	return nil
}

// evidence-reclaim-stuck-calls：改坏结果持久化、dispatch_id 关联或导出字段会红；参数不得出现在该清单。
func TestEvidenceExportIncludesReclaimStuckCalls(t *testing.T) {
	h := fileFixture(t)
	var tokenID string
	if err := h.g.db.QueryRow(`SELECT id FROM tokens WHERE hash = ?`, hashToken(h.agent)).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if err := h.g.insertCall(callRow{
		TokenID: tokenID, CallID: "c_stuck", DispatchID: "d_stuck", ParamsHash: "fingerprint",
		LeaseID: h.leaseID, Device: "mac1", Resource: "echo", Tool: "hold",
		Params: `{"private":"must-not-enter-stuck-call-list"}`, Status: proto.CallSucceeded,
	}); err != nil {
		t.Fatal(err)
	}
	h.g.registerReclaimInFlight("mac1", "rcl_stuck", []string{"echo"})
	result := proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: h.leaseID, Device: "mac1",
		Resources: []string{"echo"}, Status: proto.ReclaimQuarantine, Error: "inflight calls did not return during reclaim",
		ReclaimID: "rcl_stuck", ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "echo", Clean: proto.CleanUnknown, FailedStep: proto.ReclaimStepInflight,
			Reason: "inflight calls did not return during reclaim",
		}}, ReclaimStuckCalls: []proto.ReclaimStuckCall{{
			DispatchID: "d_stuck", Resource: "echo", Tool: "hold", StartedAt: 1_700_000_123,
		}},
	}
	payload, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var received proto.WSMessage
	if err := json.Unmarshal(payload, &received); err != nil {
		t.Fatal(err)
	}
	h.g.applyReclaimResult(received)

	_, raw := h.doRaw(t, h.agent, "GET", "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	record := evidenceJSONFromTar(t, raw)
	var stuck []map[string]json.RawMessage
	if err := json.Unmarshal(record["reclaim_stuck_calls"], &stuck); err != nil {
		t.Fatal(err)
	}
	if len(stuck) != 1 {
		t.Fatalf("reclaim_stuck_calls=%s, want one item", record["reclaim_stuck_calls"])
	}
	for key, want := range map[string]string{
		"dispatch_id": "d_stuck", "call_id": "c_stuck", "resource": "echo", "tool": "hold",
	} {
		var got string
		if err := json.Unmarshal(stuck[0][key], &got); err != nil || got != want {
			t.Fatalf("stuck call %s=%s decode=%v, want %q", key, stuck[0][key], err, want)
		}
	}
	var startedAt int64
	if err := json.Unmarshal(stuck[0]["started_at"], &startedAt); err != nil || startedAt != 1_700_000_123 {
		t.Fatalf("stuck call started_at=%s decode=%v, want 1700000123", stuck[0]["started_at"], err)
	}
	if _, exists := stuck[0]["params"]; exists {
		t.Fatalf("tool parameters leaked into reclaim_stuck_calls: %s", record["reclaim_stuck_calls"])
	}
	var operations []struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(record["operations"], &operations); err != nil {
		t.Fatal(err)
	}
	if len(operations) != 1 || operations[0].Status != proto.CallSucceeded {
		t.Fatalf("fixture operations=%+v, want retained SUCCEEDED call row", operations)
	}
}

// old-reclaim-result-empty-stuck-calls：旧 JSON 保留 inflight 隔离详情、自愈匹配，并导出空数组。
func TestEvidenceExportLegacyReclaimResultHasEmptyStuckCalls(t *testing.T) {
	h := fileFixture(t)
	const detail = "inflight: inflight calls did not return during reclaim"
	markLeasePending(t, h.harness, h.leaseID, proto.ReclaimRelease)
	h.g.registerReclaimInFlight("mac1", "rcl_legacy", []string{"echo"})
	legacy := []byte(`{"type":"reclaim_result","op":"release","lease_id":"` + h.leaseID + `","device":"mac1","resources":["echo"],"resource_verdicts":[{"resource":"echo","clean":"unknown","failed_step":"inflight","ready":false,"reason":"inflight calls did not return during reclaim"}],"status":"quarantined","error":"inflight calls did not return during reclaim","reclaim_id":"rcl_legacy"}`)
	var msg proto.WSMessage
	if err := json.Unmarshal(legacy, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg.ReclaimStuckCalls) != 0 {
		t.Fatalf("legacy result unexpectedly has stuck calls: %+v", msg.ReclaimStuckCalls)
	}
	h.g.applyReclaimResult(msg)
	var state, reason, leaseID, gotDetail string
	if err := h.g.db.QueryRow(`SELECT state, reason, lease_id, detail FROM resource_states WHERE device = ? AND resource = ?`, "mac1", "echo").
		Scan(&state, &reason, &leaseID, &gotDetail); err != nil {
		t.Fatal(err)
	}
	if state != "quarantined" || reason != quarantineReclaimFailed || leaseID != h.leaseID || gotDetail != detail {
		t.Fatalf("legacy quarantine=(%s,%s,%s,%s), want unchanged inflight detail %q", state, reason, leaseID, gotDetail, detail)
	}

	_, raw := h.doRaw(t, h.agent, "GET", "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	record := evidenceJSONFromTar(t, raw)
	var stuck []json.RawMessage
	if err := json.Unmarshal(record["reclaim_stuck_calls"], &stuck); err != nil {
		t.Fatal(err)
	}
	if len(stuck) != 0 || string(record["reclaim_stuck_calls"]) != "[]" {
		t.Fatalf("legacy reclaim_stuck_calls=%s, want []", record["reclaim_stuck_calls"])
	}
	assertOccupancy(t, h.g.db, h.leaseID, "echo", false, true)
	h.g.applyReclaimHeal("mac1", proto.WSMessage{
		Device: "mac1", LeaseID: h.leaseID, Resources: []string{"echo"}, OriginalReason: detail,
	})
	var remaining int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM resource_states WHERE device = ? AND resource = ?`, "mac1", "echo").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("legacy inflight detail did not match existing self-heal path, resource state rows=%d", remaining)
	}
	assertOccupancy(t, h.g.db, h.leaseID, "echo", false, false)
}
