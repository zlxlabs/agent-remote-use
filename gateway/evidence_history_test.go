package gateway

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEvidenceHistoryRetainsExpiredUpload(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	base := startGatewayClock(t, clock)
	nodeToken := base.addDevice(t, "mac1")
	agent := base.createAgentWithCaps(t, "exec", "mac1:exec")
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{GatewayURL: base.url, Token: nodeToken, Device: "mac1", DataDir: t.TempDir(), AllowExec: true, Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("node did not connect")
	}
	handle := leaseIDFrom(t, acquireBody(t, base, agent, map[string]any{"device": "mac1", "resource": "exec"}, http.StatusOK))
	h := &fileHarness{harness: base, agent: agent, lease: handle, leaseID: leaseRawID(handle)}
	put := putFileOK(t, h.harness, h.agent, h.lease, "input.txt", []byte("historic input"))
	unused := putFileOK(t, h.harness, h.agent, h.lease, "unused.txt", []byte("unreferenced"))
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	call := h.do(t, agent, http.MethodPost, "/v1/calls", map[string]any{"call_id": "c_history_exec", "lease_id": handle, "resource": "exec", "tool": "exec", "params": map[string]any{"argv": []string{binary, "-test.run=^TestExecFileReferencesAuthorizedBeforeDispatch$", proto.FileRefPrefix + put.FileID}, "env": map[string]string{"ARU_EXEC_FILE_TEST_CHILD": "1"}, "cwd": cwd}}, http.StatusOK)
	if !bytes.Contains(call, []byte(proto.CallSucceeded)) {
		t.Fatalf("call=%s", call)
	}
	_, before := h.doRaw(t, h.agent, http.MethodGet, "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	if bytes.Contains(evidenceJSONFromTar(t, before)["files"], []byte("content_missing")) {
		t.Fatal("live upload marked missing")
	}
	clock.Add(25 * time.Hour)
	if _, err := h.g.cleanupExpiredFiles(clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "files", put.FileID)); !os.IsNotExist(err) {
		t.Fatalf("content exists: %v", err)
	}
	if used, err := h.g.storageUsed(); err != nil || used != 0 {
		t.Fatalf("storage used=%d err=%v", used, err)
	}
	_, raw := h.doRaw(t, h.agent, http.MethodGet, "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	rec := evidenceJSONFromTar(t, raw)
	var files []struct {
		ID      string `json:"file_id"`
		Name    string `json:"name"`
		SHA     string `json:"sha256"`
		Size    int64  `json:"size"`
		Missing bool   `json:"content_missing"`
	}
	if err := json.Unmarshal(rec["files"], &files); err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("expired upload history=%+v", files)
	}
	expected := map[string]string{put.FileID: put.SHA256, unused.FileID: unused.SHA256}
	names := map[string]string{put.FileID: "input.txt", unused.FileID: "unused.txt"}
	for _, f := range files {
		if f.SHA != expected[f.ID] || f.Name != names[f.ID] || !f.Missing || (f.ID == put.FileID && f.Size != int64(len("historic input"))) || (f.ID == unused.FileID && f.Size != int64(len("unreferenced"))) {
			t.Fatalf("expired upload history=%+v", files)
		}
		delete(expected, f.ID)
	}
	if len(expected) != 0 {
		t.Fatalf("missing entries: %v", expected)
	}
	if !bytes.Contains(rec["exec_file_uses"], []byte(put.FileID)) {
		t.Fatalf("missing call reference: %s", rec["exec_file_uses"])
	}
	tr := tar.NewReader(bytes.NewReader(raw))
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	if hdr, err := tr.Next(); err != io.EOF {
		t.Fatalf("unexpected member=%v err=%v", hdr, err)
	}
	var output bytes.Buffer
	for _, op := range client.Table() {
		if op.Name == "evidence" {
			err := op.Run(&client.Env{Gateway: h.url, Token: h.agent, Stdout: &output, Stderr: io.Discard}, map[string]string{"lease": h.lease, "out": filepath.Join(t.TempDir(), "out")})
			if err != nil || (!strings.Contains(output.String(), put.FileID) || !strings.Contains(output.String(), unused.FileID)) {
				t.Fatalf("client output=%s err=%v", output.String(), err)
			}
		}
	}
	if _, err := h.g.cleanupExpiredFiles(h.g.clock.Now().Add(20 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.getFile(put.FileID); err != nil {
		t.Fatalf("unfinished lease lost record: %v", err)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, h.g.clock.Now().Unix(), h.leaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.cleanupExpiredFiles(h.g.clock.Now().Add(7 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.getFile(put.FileID); !proto.Is(err, proto.NOT_FOUND) {
		t.Fatalf("ended lease record remains: %v", err)
	}

}

func TestEvidenceHistoryAfterDeviceRemoval(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	node := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo", "mac1:fs")
	other := h.createAgent(t, "mac1:echo", "mac1:fs")
	revoked := h.createAgent(t, "mac1:echo", "mac1:fs")
	l := h.insertLeaseForToken(t, agent, "mac1", "echo", "fs")
	_, emptyTar := h.doRaw(t, agent, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusOK)
	emptyRec := evidenceJSONFromTar(t, emptyTar)
	if bytes.Contains(emptyRec["files"], []byte("content_missing")) {
		t.Fatal("empty lease marked missing")
	}
	seedUploadCall(t, h, l.ID, "echo", "history_call", "history_dispatch")
	raw := h.doNodeUpload(t, node, "/v1/node/files?dispatch_id=history_dispatch&name=artifact.txt", []byte("artifact history"))
	var put proto.FilePutResponse
	if err := json.Unmarshal(raw, &put); err != nil {
		t.Fatal(err)
	}
	if _, updated, err := h.g.persistCallResult("mac1", proto.WSMessage{DispatchID: "history_dispatch", Status: proto.CallSucceeded}); err != nil || !updated {
		t.Fatalf("persist %t %v", updated, err)
	}
	now := h.g.clock.Now().Unix()
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ?`, now, l.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now, l.ID); err != nil {
		t.Fatal(err)
	}
	l2 := h.insertLeaseForToken(t, revoked, "mac1", "echo", "fs")
	seedUploadCall(t, h, l2.ID, "echo", "revoked_call", "revoked_dispatch")
	revokedRaw := h.doNodeUpload(t, node, "/v1/node/results?dispatch_id=revoked_dispatch", []byte(`{"result":"retained"}`))
	var revokedFile proto.FilePutResponse
	if err := json.Unmarshal(revokedRaw, &revokedFile); err != nil {
		t.Fatal(err)
	}
	if _, updated, err := h.g.persistCallResult("mac1", proto.WSMessage{DispatchID: "revoked_dispatch", Status: proto.CallSucceeded}); err != nil || !updated {
		t.Fatalf("persist revoked call %t %v", updated, err)
	}
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ?`, now, l2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now, l2.ID); err != nil {
		t.Fatal(err)
	}
	token, err := h.g.lookupToken(revoked)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`DELETE FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?`, token.tokenID, "mac1", "fs"); err != nil {
		t.Fatal(err)
	}
	_, before := h.doRaw(t, agent, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusOK)
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "mac1"}, http.StatusOK)
	for _, tok := range []string{h.admin, agent} {
		_, after := h.doRaw(t, tok, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusOK)
		old, new := evidenceJSONFromTar(t, before), evidenceJSONFromTar(t, after)
		if !bytes.Equal(old["operations"], new["operations"]) || !bytes.Equal(old["files"], new["files"]) || !bytes.Contains(new["device"], []byte(`"removed"`)) {
			t.Fatalf("history changed: %s %s", new["operations"], new["device"])
		}
		tr := tar.NewReader(bytes.NewReader(after))
		if _, err := tr.Next(); err != nil {
			t.Fatal(err)
		}
		hdr, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil || !strings.Contains(hdr.Name, put.FileID) || string(body) != "artifact history" {
			t.Fatalf("artifact=%s err=%v", body, err)
		}
		path := "/v1/files/" + put.FileID
		if tok != h.admin {
			path += "?lease=" + l.ID + ".handle-secret"
		}
		_, body = h.doRaw(t, tok, http.MethodGet, path, nil, http.StatusOK)
		if string(body) != "artifact history" {
			t.Fatalf("file=%s", body)
		}
	}
	if _, err := h.g.db.Exec(`UPDATE files SET resource = '' WHERE id = ?`, put.FileID); err != nil {
		t.Fatal(err)
	}
	h.do(t, agent, http.MethodGet, "/v1/files/"+put.FileID+"?lease="+l.ID+".handle-secret", nil, http.StatusUnauthorized)
	if _, err := h.g.db.Exec(`UPDATE files SET resource = 'echo' WHERE id = ?`, put.FileID); err != nil {
		t.Fatal(err)
	}
	h.do(t, other, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusUnauthorized)
	h.do(t, revoked, http.MethodGet, "/v1/leases/"+l2.ID+"/evidence", nil, http.StatusUnauthorized)
	h.do(t, revoked, http.MethodGet, "/v1/files/"+revokedFile.FileID+"?lease="+l2.ID+".handle-secret", nil, http.StatusUnauthorized)
	if _, err := h.g.db.Exec(`UPDATE files SET content_deleted = 1 WHERE id = ?`, revokedFile.FileID); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.dir, "files", revokedFile.FileID)); err != nil {
		t.Fatal(err)
	}
	_, missingResult := h.doRaw(t, h.admin, http.MethodGet, "/v1/leases/"+l2.ID+"/evidence", nil, http.StatusBadRequest)
	if !bytes.Contains(missingResult, []byte(proto.EVIDENCE_INCOMPLETE)) {
		t.Fatalf("missing result: %s", missingResult)
	}
	h.addDevice(t, "mac1")
	newcomer := h.createAgent(t, "mac1:echo", "mac1:fs")
	h.do(t, newcomer, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusUnauthorized)
	h.do(t, agent, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusOK)
	foreignRaw := h.do(t, h.admin, http.MethodPost, "/v1/admin/tokens", map[string]string{"kind": proto.KindAgent, "user": "u2", "resources": "mac1:echo"}, http.StatusOK)
	var foreign struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(foreignRaw, &foreign); err != nil {
		t.Fatal(err)
	}
	h.do(t, foreign.Token, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusUnauthorized)
	h.do(t, newcomer, http.MethodGet, "/v1/files/"+put.FileID+"?lease="+l.ID+".handle-secret", nil, http.StatusUnauthorized)
	if _, err := h.g.db.Exec(`UPDATE files SET content_deleted = 1 WHERE id = ?`, put.FileID); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.dir, "files", put.FileID)); err != nil {
		t.Fatal(err)
	}
	_, incomplete := h.doRaw(t, h.admin, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusBadRequest)
	if !bytes.Contains(incomplete, []byte(proto.EVIDENCE_INCOMPLETE)) {
		t.Fatalf("missing output: %s", incomplete)
	}
}

func TestEvidenceHistoryCallErrorsAreStrings(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	tok, err := h.g.lookupToken(h.agent)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ id, status, text string }{{"bad", proto.CallFailed, "upstream failed"}, {"ok", proto.CallSucceeded, ""}} {
		if err := h.g.insertCall(callRow{TokenID: tok.tokenID, CallID: item.id, DispatchID: "d_" + item.id, ParamsHash: "fp", LeaseID: h.leaseID, Device: "mac1", Resource: "echo", Tool: "echo", Params: "{}", Status: proto.CallRunning}); err != nil {
			t.Fatal(err)
		}
		if _, updated, err := h.g.persistCallResult("mac1", proto.WSMessage{DispatchID: "d_" + item.id, Status: item.status, Error: item.text}); err != nil || !updated {
			t.Fatalf("persist: %v %v", updated, err)
		}
	}
	_, raw := h.doRaw(t, h.agent, http.MethodGet, "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	rec := evidenceJSONFromTar(t, raw)
	var ops []struct {
		ID    string `json:"call_id"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec["operations"], &ops); err != nil {
		t.Fatalf("error fields are not strings: %v", err)
	}
	got := map[string]string{}
	for _, op := range ops {
		got[op.ID] = op.Error
	}
	if got["bad"] != "upstream failed" || got["ok"] != "" || len(got) != 2 {
		t.Fatalf("errors=%v", got)
	}
}

func TestEvidenceHistoryLegacyMigration(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := occupancyDB(t, dir)
	seed0406Baseline(t, db)
	now := time.Now().Unix()
	if _, err := db.Exec(`INSERT INTO devices(name,node_token_id,status,created_at) VALUES ('mac1','legacy-node','offline',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO leases(id,device,holder_token_id,ttl_seconds,created_at,expires_at,released_at) VALUES ('legacy-same-second','mac1','tok_a',60,?,?,?)`, now, now+60, now+1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO lease_resources(lease_id,device,resource,released_at) VALUES ('legacy-same-second','mac1','echo',?)`, now+1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO devices(name,node_token_id,status,created_at) VALUES ('gone','new-node','offline',?)`, now-30); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO leases(id,device,holder_token_id,ttl_seconds,created_at,expires_at,released_at) VALUES ('legacy-removed','gone','tok_a',60,?,?,?)`, now-120, now-60, now-60); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO lease_resources(lease_id,device,resource,released_at) VALUES ('legacy-removed','gone','echo',?)`, now-60); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO files(id,user_id,name,sha256,size,device,resource,lease_id,kind,created_at,expire_at) VALUES ('f_legacy','u1','old.txt','digest',3,'mac1','echo','l_0409_active','input',?,?)`, now, now+3600); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "files", "f_legacy"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	h := startGatewayAt(t, dir)
	var activeRemoved, oldRemoved, sameRemoved string
	var allowed, deleted, sameAllowed int
	if err := h.g.db.QueryRow(`SELECT removed_device_id,removed_holder_authorized FROM leases WHERE id = 'legacy-same-second'`).Scan(&sameRemoved, &sameAllowed); err != nil {
		t.Fatal(err)
	}
	if sameRemoved != "legacy" || sameAllowed != 0 {
		t.Fatalf("ambiguous legacy: removed=%s authorized=%d", sameRemoved, sameAllowed)
	}
	if err := h.g.db.QueryRow(`SELECT removed_device_id FROM leases WHERE id = 'l_0409_active'`).Scan(&activeRemoved); err != nil {
		t.Fatal(err)
	}
	if err := h.g.db.QueryRow(`SELECT removed_device_id,removed_holder_authorized FROM leases WHERE id = 'legacy-removed'`).Scan(&oldRemoved, &allowed); err != nil {
		t.Fatal(err)
	}
	if err := h.g.db.QueryRow(`SELECT content_deleted FROM files WHERE id = 'f_legacy'`).Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	f, err := h.g.getFile("f_legacy")
	content, readErr := os.ReadFile(filepath.Join(dir, "files", "f_legacy"))
	if readErr != nil || string(content) != "old" {
		t.Fatalf("legacy content=%q err=%v", content, readErr)
	}
	if err != nil || f.Name != "old.txt" || f.Size != 3 || activeRemoved != "" || oldRemoved != "legacy" || allowed != 0 || deleted != 0 {
		t.Fatalf("migrated file=%+v active=%s removed=%s allowed=%d deleted=%d err=%v", f, activeRemoved, oldRemoved, allowed, deleted, err)
	}
}

func TestEvidenceHistoryUnexpectedMissingInputExpiresWithLease(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	put := putFileOK(t, h.harness, h.agent, h.lease, "missing.txt", []byte("input"))
	if err := os.Remove(filepath.Join(h.dir, "files", put.FileID)); err != nil {
		t.Fatal(err)
	}
	_, raw := h.doRaw(t, h.agent, http.MethodGet, "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusBadRequest)
	if !bytes.Contains(raw, []byte(proto.EVIDENCE_INCOMPLETE)) {
		t.Fatalf("premature missing input: %s", raw)
	}
	if _, err := h.g.cleanupExpiredFiles(h.g.clock.Now().Add(25 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, raw = h.doRaw(t, h.agent, http.MethodGet, "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	rec := evidenceJSONFromTar(t, raw)
	if !bytes.Contains(rec["files"], []byte(put.FileID)) || !bytes.Contains(rec["files"], []byte(`"content_missing": true`)) {
		t.Fatalf("expired missing file: %s", rec["files"])
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, h.g.clock.Now().Unix(), h.leaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.cleanupExpiredFiles(h.g.clock.Now().Add(7 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.getFile(put.FileID); !proto.Is(err, proto.NOT_FOUND) {
		t.Fatalf("expired record: %v", err)
	}
}

func TestEvidenceHistoryMarkedContentIsNotServedAndIsCleaned(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	put := putFileOK(t, h.harness, h.agent, h.lease, "residual.txt", []byte("residual"))
	if _, err := h.g.db.Exec(`UPDATE files SET content_deleted = 1 WHERE id = ?`, put.FileID); err != nil {
		t.Fatal(err)
	}
	if used, err := h.g.storageUsed(); err != nil || used != int64(len("residual")) {
		t.Fatalf("residual quota=%d err=%v", used, err)
	}
	_, raw := h.doRaw(t, h.agent, http.MethodGet, "/v1/leases/"+h.leaseID+"/evidence", nil, http.StatusOK)
	rec := evidenceJSONFromTar(t, raw)
	if !bytes.Contains(rec["files"], []byte(put.FileID)) || !bytes.Contains(rec["files"], []byte(`"content_missing": true`)) {
		t.Fatalf("manifest=%s", rec["files"])
	}
	tr := tar.NewReader(bytes.NewReader(raw))
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	if hdr, err := tr.Next(); err != io.EOF {
		t.Fatalf("unexpected member=%v err=%v", hdr, err)
	}
	h.doRaw(t, h.agent, http.MethodGet, "/v1/files/"+put.FileID+"?lease="+h.lease, nil, http.StatusNotFound)
	h.doRaw(t, h.admin, http.MethodGet, "/v1/files/"+put.FileID, nil, http.StatusNotFound)
	h.doRaw(t, h.node, http.MethodGet, "/v1/node/files/"+put.FileID, nil, http.StatusNotFound)
	if _, err := h.g.cleanupExpiredFiles(h.g.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "files", put.FileID)); !os.IsNotExist(err) {
		t.Fatalf("residual remains: %v", err)
	}
	if used, err := h.g.storageUsed(); err != nil || used != 0 {
		t.Fatalf("after cleanup quota=%d err=%v", used, err)
	}
}

func TestEvidenceHistoryLiveFileGrantRemainsPerResource(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo", "mac1:fs")
	l := h.insertLeaseForToken(t, agent, "mac1", "echo", "fs")
	seedUploadCall(t, h, l.ID, "echo", "live_file_call", "live_file_dispatch")
	raw := h.doNodeUpload(t, nodeToken, "/v1/node/files?dispatch_id=live_file_dispatch&name=live.txt", []byte("available"))
	var put proto.FilePutResponse
	if err := json.Unmarshal(raw, &put); err != nil {
		t.Fatal(err)
	}
	token, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`DELETE FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?`, token.tokenID, "mac1", "fs"); err != nil {
		t.Fatal(err)
	}
	_, content := h.doRaw(t, agent, http.MethodGet, "/v1/files/"+put.FileID+"?lease="+l.ID+".handle-secret", nil, http.StatusOK)
	if string(content) != "available" {
		t.Fatalf("content=%q", content)
	}
	if _, err := h.g.db.Exec(`DELETE FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?`, token.tokenID, "mac1", "echo"); err != nil {
		t.Fatal(err)
	}
	_, denied := h.doRaw(t, agent, http.MethodGet, "/v1/files/"+put.FileID+"?lease="+l.ID+".handle-secret", nil, http.StatusUnauthorized)
	if !bytes.Contains(denied, []byte("file resource is not in token whitelist")) {
		t.Fatalf("denial=%s", denied)
	}
	if _, err := h.g.db.Exec(`UPDATE files SET lease_id = 'missing-lease' WHERE id = ?`, put.FileID); err != nil {
		t.Fatal(err)
	}
	_, content = h.doRaw(t, h.admin, http.MethodGet, "/v1/files/"+put.FileID, nil, http.StatusOK)
	if string(content) != "available" {
		t.Fatalf("admin content=%q", content)
	}
}

func TestEvidenceHistoryPreviousLeaseDeviceGenerations(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	var previous string
	var priorGeneration string
	oldPrevious := map[string][]byte{}
	for generation := 0; generation < 3; generation++ {
		h.addDevice(t, "mac1")
		previous = ""
		for i := 0; i < 2; i++ {
			clock.Add(time.Second)
			agent := h.createAgent(t, "mac1:echo")
			l := h.insertLeaseForToken(t, agent, "mac1", "echo")
			_, raw := h.doRaw(t, h.admin, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusOK)
			before := evidenceJSONFromTar(t, raw)["previous_lease_ended_normally"]
			var prev map[string]struct {
				ID string `json:"lease_id"`
			}
			if err := json.Unmarshal(before, &prev); err != nil || prev["echo"].ID != previous {
				t.Fatalf("generation=%d prev=%s want=%s old=%s err=%v", generation, before, previous, priorGeneration, err)
			}
			now := clock.Now().Unix()
			if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ?`, now, l.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now, l.ID); err != nil {
				t.Fatal(err)
			}
			previous = l.ID
			if i == 1 {
				h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "mac1"}, http.StatusOK)
				_, after := h.doRaw(t, h.admin, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusOK)
				if !bytes.Equal(before, evidenceJSONFromTar(t, after)["previous_lease_ended_normally"]) {
					t.Fatal("previous lease changed after removal")
				}
				oldPrevious[l.ID] = before
				for oldID, expected := range oldPrevious {
					_, oldTar := h.doRaw(t, h.admin, http.MethodGet, "/v1/leases/"+oldID+"/evidence", nil, http.StatusOK)
					if !bytes.Equal(expected, evidenceJSONFromTar(t, oldTar)["previous_lease_ended_normally"]) {
						t.Fatalf("previous changed for %s", oldID)
					}
				}
			}
		}
		priorGeneration = previous
	}
}

func TestEvidenceLegacyGenerationUnknown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := occupancyDB(t, dir)
	seed0406Baseline(t, db)
	now := time.Now().Unix()
	if _, err := db.Exec(`INSERT INTO tokens(id,kind,hash,user_id,created_at) VALUES ('tok_a','agent','legacy-holder','u1',?), ('admin','admin',?,'',?)`, now, hashToken("test-admin"), now); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"legacy-generation-one", "legacy-generation-two"} {
		when := now - 1000 + int64(i)*100
		if _, err := db.Exec(`INSERT INTO leases(id,device,holder_token_id,ttl_seconds,created_at,expires_at,released_at) VALUES (?,'old','tok_a',60,?,?,?)`, id, when, when+60, when+60); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO lease_resources(lease_id,device,resource,released_at) VALUES (?,'old','echo',?)`, id, when+60); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	h := startGatewayAt(t, dir)
	for _, id := range []string{"legacy-generation-one", "legacy-generation-two"} {
		_, raw := h.doRaw(t, "test-admin", http.MethodGet, "/v1/leases/"+id+"/evidence", nil, http.StatusOK)
		prev := evidenceJSONFromTar(t, raw)["previous_lease_ended_normally"]
		var got map[string]struct {
			ID    string `json:"lease_id"`
			Ended *bool  `json:"ended_normally"`
			Note  string `json:"note"`
		}
		if err := json.Unmarshal(prev, &got); err != nil || got["echo"].ID != "" || got["echo"].Ended != nil || got["echo"].Note != "device generation unknown" {
			t.Errorf("%s previous=%s err=%v", id, prev, err)
		}
	}
}

func TestEvidencePriorGenerationDoesNotDiscloseHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := occupancyDB(t, dir)
	seed0406Baseline(t, db)
	now := time.Now().Unix() - 100
	if _, err := db.Exec(`INSERT INTO tokens(id,kind,hash,user_id,created_at) VALUES ('admin','admin',?,'',?)`, hashToken("test-admin"), now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO devices(name,node_token_id,status,created_at) VALUES ('mac1','legacy-node','offline',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO leases(id,device,holder_token_id,ttl_seconds,created_at,expires_at,released_at) VALUES ('ambiguous','mac1','tok_a',60,?,?,?)`, now, now+60, now+1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO lease_resources(lease_id,device,resource,released_at) VALUES ('ambiguous','mac1','legacy-test',?)`, now+1); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	h := startGatewayAt(t, dir)
	h.admin = "test-admin"
	agent := h.createAgent(t, "mac1:legacy-test")
	l := h.insertLeaseForToken(t, agent, "mac1", "legacy-test")
	check := func(want string) []byte {
		_, raw := h.doRaw(t, h.admin, http.MethodGet, "/v1/leases/"+l.ID+"/evidence", nil, http.StatusOK)
		prev := evidenceJSONFromTar(t, raw)["previous_lease_ended_normally"]
		if !bytes.Contains(prev, []byte(want)) {
			t.Fatalf("previous=%s want %s", prev, want)
		}
		return prev
	}
	before := check("no earlier lease attributable to this device registration")
	var previous map[string]struct {
		ID    string `json:"lease_id"`
		Ended *bool  `json:"ended_normally"`
		Note  string `json:"note"`
	}
	if err := json.Unmarshal(before, &previous); err != nil || previous["legacy-test"].ID != "" || previous["legacy-test"].Ended != nil || previous["legacy-test"].Note != "no earlier lease attributable to this device registration" {
		t.Fatalf("previous=%s err=%v", before, err)
	}
	for _, generation := range []string{"removed-generation", "absent"} {
		if generation == "absent" {
			if _, err := h.g.db.Exec(`UPDATE leases SET device = 'other' WHERE id = 'ambiguous'`); err != nil {
				t.Fatal(err)
			}
		} else if _, err := h.g.db.Exec(`UPDATE leases SET removed_device_id = ? WHERE id = 'ambiguous'`, generation); err != nil {
			t.Fatal(err)
		}
		if got := check("no earlier lease attributable to this device registration"); !bytes.Equal(before, got) {
			t.Fatalf("generation=%s before=%s got=%s", generation, before, got)
		}
	}
	if previous, err := h.g.previousLeaseOfResource(l.ID, "mac1", "never-used", time.Now().Unix()); err != nil || previous != nil {
		t.Fatalf("unexpected previous=%+v err=%v", previous, err)
	}
	now = time.Now().Unix()
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ?`, now, l.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now, l.ID); err != nil {
		t.Fatal(err)
	}
	secondAgent := h.createAgent(t, "mac1:legacy-test")
	second := h.insertLeaseForToken(t, secondAgent, "mac1", "legacy-test")
	if _, err := h.g.db.Exec(`UPDATE leases SET created_at = created_at + 10 WHERE id = ?`, second.ID); err != nil {
		t.Fatal(err)
	}
	if previous, err := h.g.previousLeaseOfResource(second.ID, "mac1", "legacy-test", second.CreatedAt.Unix()+10); err != nil || previous == nil || previous.ID != l.ID {
		t.Fatalf("same-generation previous=%+v err=%v", previous, err)
	}
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ?`, now, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = 'l_0409_active'`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = 'l_0409_active'`, now); err != nil {
		t.Fatal(err)
	}
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "mac1"}, http.StatusOK)
	if after := check("no earlier lease attributable to this device registration"); !bytes.Equal(before, after) {
		t.Fatalf("before=%s after=%s", before, after)
	}
}

func TestEvidenceExpiredOrphanInputsRemoved(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	ids := []string{}
	for _, leaseID := range []string{"", "missing-lease", h.leaseID} {
		put := putFileOK(t, h.harness, h.agent, h.lease, "orphan.txt", []byte("content"))
		ids = append(ids, put.FileID)
		if _, err := h.g.db.Exec(`UPDATE files SET lease_id = ? WHERE id = ?`, leaseID, put.FileID); err != nil {
			t.Fatal(err)
		}
	}
	now := h.g.clock.Now().Add(25 * time.Hour)
	if _, err := h.g.cleanupExpiredFiles(now); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		var count int
		if err := h.g.db.QueryRow(`SELECT count(*) FROM files WHERE id = ?`, id).Scan(&count); err != nil {
			t.Fatal(err)
		}
		want := 0
		if i == 2 {
			want = 1
		}
		if count != want {
			t.Fatalf("file %d count=%d want=%d", i, count, want)
		}
		if _, err := os.Stat(filepath.Join(h.dir, "files", id)); !os.IsNotExist(err) {
			t.Fatalf("file %d bytes remain: %v", i, err)
		}
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now.Unix(), h.leaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.cleanupExpiredFiles(now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var retained int
	if err := h.g.db.QueryRow(`SELECT count(*) FROM files WHERE id = ?`, ids[2]).Scan(&retained); err != nil || retained != 1 {
		t.Fatalf("recently ended lease retained=%d err=%v", retained, err)
	}
}
