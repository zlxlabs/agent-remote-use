package gateway

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRetentionSweepViaSweeper(t *testing.T) {
	old := heartbeatInterval
	heartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { heartbeatInterval = old })

	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agent := h.createAgent(t, "mac1:echo")
	nodeTok := h.addDevice(t, "mac1")
	startFileNode(t, h, "mac1", nodeTok)

	leaseA := acquireEcho(t, h, agent)
	temp := putFileOK(t, h, agent, leaseA, "temp.txt", []byte("temp-bytes"))
	seedUploadCall(t, h, leaseRawID(leaseA), "echo", "c_art", "d_art")
	_, araw := h.doRaw(t, nodeTok, "POST", "/v1/node/files?dispatch_id=d_art&name=art.bin", []byte("artifact"), http.StatusOK)
	var art proto.FilePutResponse
	if err := json.Unmarshal(araw, &art); err != nil {
		t.Fatal(err)
	}
	callA := retentionCall(t, h, agent, leaseA)
	auditBefore := loadCallByID(t, h.g, callA)
	if auditBefore == nil || !auditBefore.Result.Valid || auditBefore.Result.String == "" {
		t.Fatal("call A missing result before retention")
	}
	h.do(t, agent, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseA}, http.StatusOK)
	waitResourceClean(t, h, "mac1", "echo")

	clock.Add(proto.TempFileRetention + time.Second)
	waitUntil(t, 2*time.Second, "temp file still present after 24h sweep", func() bool {
		return !fileContentExists(h.g, temp.FileID)
	})
	retained, err := h.g.getFile(temp.FileID)
	if err != nil || !retained.ContentDeleted || retained.SHA256 != temp.SHA256 {
		t.Fatalf("expired upload record=%+v err=%v", retained, err)
	}
	if !fileRowExists(t, h.g, art.FileID) || !fileContentExists(h.g, art.FileID) {
		t.Fatal("artifact removed before 7d")
	}
	if !callRowExists(t, h.g, callA) {
		t.Fatal("call A removed before 7d after release")
	}

	callKeep := insertUnreleasedCall(t, h.g, clock.Now())

	clock.Add(proto.ArtifactRetention)
	waitUntil(t, 2*time.Second, "8d: artifact still present or result not cleared", func() bool {
		row := loadCallByID(t, h.g, callA)
		return !fileRowExists(t, h.g, temp.FileID) && !fileRowExists(t, h.g, art.FileID) && !fileContentExists(h.g, art.FileID) &&
			row != nil && !row.Result.Valid
	})
	auditAt8d := loadCallByID(t, h.g, callA)
	if auditAt8d == nil {
		t.Fatal("call A row deleted at 8d")
	}
	assertCallAuditUnchanged(t, auditBefore, auditAt8d)
	if !callRowExists(t, h.g, callKeep) {
		t.Fatal("unreleased call deleted at 8d")
	}

	clock.Add(83 * 24 * time.Hour)
	waitUntil(t, 2*time.Second, "91d: released call row still present", func() bool {
		return !callRowExists(t, h.g, callA)
	})
	if !callRowExists(t, h.g, callKeep) {
		t.Fatal("unreleased call deleted at 91d")
	}
}

func TestRetentionSweepRetriesBusyFile(t *testing.T) {
	old := heartbeatInterval
	heartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { heartbeatInterval = old })

	clock := newStepClock()
	h := startGatewayClock(t, clock)
	id := "f_busyretention000000000000001"
	now := clock.Now().Unix()
	insertUnreleasedCall(t, h.g, clock.Now())
	const leaseID = "l_retentionkeep00000000000001"
	path := filepath.Join(h.g.filesDir(), id)
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "held"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.g.insertFile(fileRow{
		ID: id, UserID: "u1", Name: "busy.bin", SHA256: "00", Size: 1,
		Kind: "input", LeaseID: leaseID, CreatedAt: now, ExpireAt: now - 1,
	}); err != nil {
		t.Fatal(err)
	}

	var sweeps atomic.Uint64
	sweepWake := make(chan struct{}, 1)
	retentionSweepTestHookMu.Lock()
	retentionSweepTestHook = func(g *Gateway) {
		if g != h.g {
			return
		}
		sweeps.Add(1)
		select {
		case sweepWake <- struct{}{}:
		default:
		}
	}
	retentionSweepTestHookMu.Unlock()
	t.Cleanup(func() {
		retentionSweepTestHookMu.Lock()
		retentionSweepTestHook = nil
		retentionSweepTestHookMu.Unlock()
	})
	waitForSweeps := func(target uint64, failMsg string) {
		t.Helper()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for sweeps.Load() < target {
			select {
			case <-sweepWake:
			case <-timer.C:
				t.Fatal(failMsg)
			}
		}
	}

	// 旧 sweep 若恰在插入前启动，最多有一个；三个完成事件保证至少两个完整 sweep 在插入后开始。
	waitForSweeps(3, "timed out waiting for busy-file sweeps")
	if !fileRowExists(t, h.g, id) {
		t.Fatal("busy file row deleted while remove still failing")
	}
	busy, err := h.g.getFile(id)
	if err != nil || !busy.ContentDeleted || busy.SHA256 != "00" || !fileContentExists(h.g, id) {
		t.Fatalf("busy record=%+v err=%v", busy, err)
	}
	completedBeforeUnlock := sweeps.Load()
	if err := os.Remove(filepath.Join(path, "held")); err != nil {
		t.Fatal(err)
	}
	// 释放时可能已有一个 sweep 在执行；再等两个完成事件，保证至少一个 sweep 在释放后开始。
	waitForSweeps(completedBeforeUnlock+2, "timed out waiting for unlocked-file sweep")
	retained, err := h.g.getFile(id)
	if err != nil || !retained.ContentDeleted || retained.SHA256 != "00" || fileContentExists(h.g, id) {
		t.Fatalf("unlocked file record=%+v err=%v content_exists=%t", retained, err, fileContentExists(h.g, id))
	}
	if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now, leaseID); err != nil {
		t.Fatal(err)
	}
	completedBeforeExpiry := sweeps.Load()
	clock.Add(proto.ArtifactRetention)
	waitForSweeps(completedBeforeExpiry+2, "timed out waiting for record expiry sweep")
	if fileRowExists(t, h.g, id) {
		t.Fatal("input record remains after lease retention")
	}
}

func loadCallByID(t *testing.T, g *Gateway, callID string) *callRow {
	t.Helper()
	row := g.db.QueryRow(
		`SELECT token_id, call_id, dispatch_id, params_hash, lease_id, device, resource, tool, params, status, result, error, created_at
		 FROM calls WHERE call_id = ?`, callID,
	)
	var c callRow
	if err := row.Scan(&c.TokenID, &c.CallID, &c.DispatchID, &c.ParamsHash, &c.LeaseID, &c.Device, &c.Resource, &c.Tool, &c.Params, &c.Status, &c.Result, &c.Err, &c.CreatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		t.Fatal(err)
	}
	return &c
}

func assertCallAuditUnchanged(t *testing.T, before, after *callRow) {
	t.Helper()
	if before.TokenID != after.TokenID || before.CallID != after.CallID ||
		before.DispatchID != after.DispatchID || before.ParamsHash != after.ParamsHash ||
		before.LeaseID != after.LeaseID || before.Device != after.Device ||
		before.Resource != after.Resource || before.Tool != after.Tool ||
		before.Params != after.Params || before.Status != after.Status ||
		before.CreatedAt != after.CreatedAt ||
		before.Err.Valid != after.Err.Valid || before.Err.String != after.Err.String {
		t.Fatalf("audit columns changed: before=%+v after=%+v", before, after)
	}
}

func insertUnreleasedCall(t *testing.T, g *Gateway, now time.Time) string {
	t.Helper()
	leaseID := "l_retentionkeep00000000000001"
	callID := "c_retentionkeep00000000000001"
	exp := now.Add(400 * 24 * time.Hour).Unix()
	if _, err := g.db.Exec(
		`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?,?,?,?,?,?)`,
		leaseID, "mac1", "t_keep", 3600, now.Unix(), exp,
	); err != nil {
		t.Fatal(err)
	}
	if err := g.insertCall(callRow{
		TokenID: "t_keep", CallID: callID, ParamsHash: "x",
		LeaseID: leaseRawID(leaseID), Device: "mac1", Resource: "echo", Tool: "echo",
		Params: `{}`, Status: proto.CallSucceeded,
	}); err != nil {
		t.Fatal(err)
	}
	return callID
}

func acquireEcho(t *testing.T, h *harness, agent string) string {
	t.Helper()
	raw := acquireBody(t, h, agent, map[string]any{"holder": "t",
		"device": "mac1", "resource": "echo", "ttl_seconds": 3600,
	}, http.StatusOK)
	var lo struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &lo); err != nil {
		t.Fatal(err)
	}
	return lo.LeaseID
}

func retentionCall(t *testing.T, h *harness, tok, leaseID string) string {
	t.Helper()
	callID, err := proto.NewID("c_")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{
		"call_id": callID, "lease_id": leaseID, "resource": "echo", "tool": "echo",
		"params": json.RawMessage(`{"message":"retention"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, h.url+"/v1/calls", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(proto.CallSucceeded)) {
		t.Fatalf("call status=%d body=%s", resp.StatusCode, raw)
	}
	return callID
}

func fileRowExists(t *testing.T, g *Gateway, id string) bool {
	t.Helper()
	var n int
	if err := g.db.QueryRow(`SELECT COUNT(1) FROM files WHERE id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func callRowExists(t *testing.T, g *Gateway, callID string) bool {
	t.Helper()
	var n int
	if err := g.db.QueryRow(`SELECT COUNT(1) FROM calls WHERE call_id = ?`, callID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func fileContentExists(g *Gateway, id string) bool {
	_, err := os.Stat(filepath.Join(g.filesDir(), id))
	return err == nil
}

func waitUntil(t *testing.T, timeout time.Duration, failMsg string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if ok() {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatal(failMsg)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
