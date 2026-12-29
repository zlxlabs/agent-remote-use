package gateway

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestEvidenceExportRequiresAllLeaseResourceGrants(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeToken, map[string]string{"echo": "echo", lease.ResourceDesktop: "desktop"})
	const desktop = "mac1:" + lease.ResourceDesktop
	holder := h.createAgent(t, desktop, "mac1:echo")
	full := h.createAgent(t, desktop, "mac1:echo")
	partial := h.createAgent(t, desktop)
	l := h.insertLeaseForToken(t, holder, "mac1", lease.ResourceDesktop, "echo")

	const artifact = "echo-artifact"
	if err := h.g.insertCall(callRow{
		TokenID: l.HolderTokenID, CallID: "c_echo", DispatchID: "d_echo", ParamsHash: "fingerprint",
		LeaseID: l.ID, Device: "mac1", Resource: "echo", Tool: "echo",
		Params: `{"text":"echo-audit"}`, Status: proto.CallRunning,
	}); err != nil {
		t.Fatal(err)
	}
	raw := h.doNodeUpload(t, nodeToken, "/v1/node/files?dispatch_id=d_echo&name=artifact.bin", []byte(artifact))
	var put proto.FilePutResponse
	if err := json.Unmarshal(raw, &put); err != nil {
		t.Fatal(err)
	}
	if _, updated, err := h.g.persistCallResult("mac1", proto.WSMessage{
		DispatchID: "d_echo", Status: proto.CallSucceeded,
		Result: json.RawMessage(`{"path":"aru-file:` + put.FileID + `"}`),
	}); err != nil || !updated {
		t.Fatalf("persist echo result updated=%v err=%v", updated, err)
	}
	// 已归还的资源仍有历史调用及产物，不能只检查活跃资源。
	// B1 占用模型：经真实归还入口交还 echo，租约仍持有 desktop、继续进行中。
	h.do(t, holder, http.MethodPost, "/v1/leases/release", map[string]string{
		"lease_id": l.ID + ".handle-secret", "resource": "echo",
	}, http.StatusOK)
	node.readFrame(t, "release pushes remaining grants")
	order := node.readFrame(t, "echo reclaim dispatch")
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: l.ID,
		Op: order.Reason, Resources: order.Resources, Status: proto.ReclaimOK, ReclaimID: order.ReclaimID})

	for _, tc := range []struct {
		name, token string
		status      int
	}{
		{"partial", partial, http.StatusUnauthorized},
		{"full", full, http.StatusOK},
		{"admin", h.admin, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			resp := httptest.NewRecorder()
			h.g.Handler().ServeHTTP(resp, req)
			if resp.Code != tc.status {
				t.Fatalf("evidence status=%d, want %d", resp.Code, tc.status)
			}
			if tc.status == http.StatusUnauthorized {
				var denied proto.Error
				if err := json.Unmarshal(resp.Body.Bytes(), &denied); err != nil || denied.Code != proto.UNAUTHORIZED {
					t.Fatalf("want only an UNAUTHORIZED JSON error, got %+v (decode: %v)", denied, err)
				}
				return
			}

			tr := tar.NewReader(resp.Body)
			hdr, err := tr.Next()
			if err != nil || hdr.Name != "evidence.json" {
				t.Fatalf("first tar member=%v err=%v, want evidence.json", hdr, err)
			}
			var rec struct {
				Files []struct {
					ID       string `json:"file_id"`
					Resource string `json:"resource"`
				} `json:"files"`
				Operations []struct {
					ID       string            `json:"call_id"`
					Resource string            `json:"resource"`
					Params   map[string]string `json:"params"`
				} `json:"operations"`
			}
			if err := json.NewDecoder(tr).Decode(&rec); err != nil {
				t.Fatal(err)
			}
			if len(rec.Files) != 1 || rec.Files[0].ID != put.FileID || rec.Files[0].Resource != "echo" {
				t.Fatalf("unexpected manifest files: %+v", rec.Files)
			}
			if len(rec.Operations) != 1 || rec.Operations[0].ID != "c_echo" || rec.Operations[0].Resource != "echo" || rec.Operations[0].Params["text"] != "echo-audit" {
				t.Fatalf("unexpected manifest operations: %+v", rec.Operations)
			}
			hdr, err = tr.Next()
			if err != nil || hdr.Name != "files/"+put.FileID+"/artifact.bin" {
				t.Fatalf("second tar member=%v err=%v, want uploaded artifact", hdr, err)
			}
			content, err := io.ReadAll(tr)
			if err != nil || string(content) != artifact {
				t.Fatalf("artifact=%q err=%v, want %q", content, err, artifact)
			}
			if hdr, err := tr.Next(); err != io.EOF {
				t.Fatalf("extra tar member=%v err=%v", hdr, err)
			}
		})
	}
}

func TestEvidenceExportFailsWhenArtifactMissing(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
			Reason: "inflight calls did not return during reclaim", Seq: 1, ActorPossible: true,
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

// V6 reclaim can lack call evidence while still preserving its quarantine detail.
func TestEvidenceExportReclaimResultHasEmptyStuckCalls(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	const detail = "inflight: inflight calls did not return during reclaim"
	markLeasePending(t, h.harness, h.leaseID, proto.ReclaimRelease)
	h.g.registerReclaimInFlight("mac1", "rcl_legacy", []string{"echo"})
	legacy := []byte(`{"type":"reclaim_result","op":"release","lease_id":"` + h.leaseID + `","device":"mac1","resources":["echo"],"resource_verdicts":[{"resource":"echo","clean":"unknown","failed_step":"inflight","ready":false,"seq":1,"actor_possible":true,"reason":"inflight calls did not return during reclaim"}],"status":"quarantined","error":"inflight calls did not return during reclaim","reclaim_id":"rcl_legacy"}`)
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
		Type: proto.WSReclaimHealed, Device: "mac1", LeaseID: h.leaseID, BootID: "boot_current",
		Resources: []string{"echo"}, OriginalReason: detail, ReturnedDispatchIDs: &[]string{},
	})
	assertResourceState(t, h.harness, "mac1", "echo", "quarantined")
	assertOccupancy(t, h.g.db, h.leaseID, "echo", false, true)
}

// TestEvidenceExportSanitizesResultAndInvalidFileNames 锁定 B5：
// call_id 含路径分隔符或 Windows 非法字符时，result-<call_id> 产物名与
// 证据清单均必须满足 proto.ValidFileName 与 filepath.IsLocal，不被客户端校验拒收。
func TestEvidenceExportSanitizesResultAndInvalidFileNames(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	tok, err := h.g.lookupToken(h.agent)
	if err != nil {
		t.Fatal(err)
	}
	badCallID := "job/1:step*2?x"
	if err := h.g.insertCall(callRow{
		TokenID: tok.tokenID, CallID: badCallID, DispatchID: "d_bad_call", ParamsHash: "fp",
		LeaseID: h.leaseID, Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallRunning,
	}); err != nil {
		t.Fatal(err)
	}
	q := url.Values{}
	q.Set("dispatch_id", "d_bad_call")
	raw := h.doNodeUpload(t, h.node, "/v1/node/results?"+q.Encode(), []byte(`{"ok":true}`))
	var put proto.FilePutResponse
	if err := json.Unmarshal(raw, &put); err != nil {
		t.Fatal(err)
	}
	if !proto.ValidFileName(put.Name) || !filepath.IsLocal(put.Name) {
		t.Fatalf("result upload name %q failed ValidFileName/IsLocal", put.Name)
	}

	// 同时写入一条历史坏文件名（如 Windows 保留名 CON）以验证导出端兜底。
	sha, size, err := h.g.writeFileContent("f_legacy_bad", bytes.NewReader([]byte("legacy")))
	if err != nil {
		t.Fatal(err)
	}
	now := h.g.clock.Now().Unix()
	if err := h.g.insertFile(fileRow{
		ID: "f_legacy_bad", UserID: tok.user, Name: "CON", SHA256: sha, Size: size,
		Device: "mac1", Resource: "echo", LeaseID: h.leaseID, Kind: "output",
		CreatedAt: now, ExpireAt: now + 3600,
	}); err != nil {
		t.Fatal(err)
	}

	_, tarBytes := h.doRaw(t, h.agent, "GET", "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	members := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(tarBytes))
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
	var manifest struct {
		Files []struct {
			FileID string `json:"file_id"`
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(members["evidence.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 2 {
		t.Fatalf("manifest files=%d want 2", len(manifest.Files))
	}
	for _, f := range manifest.Files {
		if !filepath.IsLocal(f.Name) || !proto.ValidFileName(f.Name) {
			t.Fatalf("evidence manifest file %s has invalid name %q", f.FileID, f.Name)
		}
		memberPath := "files/" + f.FileID + "/" + f.Name
		data, ok := members[memberPath]
		if !ok {
			t.Fatalf("tar missing member %q matching manifest", memberPath)
		}
		if int64(len(data)) != f.Size {
			t.Fatalf("%s size=%d want=%d", memberPath, len(data), f.Size)
		}
	}
}
