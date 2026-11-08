package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	nq := leaseQuery(leaseA, "art.bin")
	nq.Set("resource", "echo")
	_, araw := h.doRaw(t, nodeTok, "POST", "/v1/node/files?"+nq.Encode(), []byte("artifact"), http.StatusOK)
	var art proto.FilePutResponse
	if err := json.Unmarshal(araw, &art); err != nil {
		t.Fatal(err)
	}
	callA := retentionCall(t, h, agent, leaseA)
	h.do(t, agent, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseA}, http.StatusOK)
	waitResourceClean(t, h, "mac1", "echo")

	clock.Add(proto.TempFileRetention + time.Second)
	waitUntil(t, 2*time.Second, "temp file still present after 24h sweep", func() bool {
		return !fileRowExists(t, h.g, temp.FileID) && !fileContentExists(h.g, temp.FileID)
	})
	if !fileRowExists(t, h.g, art.FileID) || !fileContentExists(h.g, art.FileID) {
		t.Fatal("artifact removed before 7d")
	}
	if !callRowExists(t, h.g, callA) {
		t.Fatal("call A removed before 7d after release")
	}

	callKeep := insertUnreleasedCall(t, h.g, clock.Now())

	clock.Add(proto.ArtifactRetention)
	waitUntil(t, 2*time.Second, "expired artifact or released call still present", func() bool {
		return !fileRowExists(t, h.g, art.FileID) && !fileContentExists(h.g, art.FileID) && !callRowExists(t, h.g, callA)
	})
	if !callRowExists(t, h.g, callKeep) {
		t.Fatal("unreleased call deleted")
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
	if err := h.g.insertFile(fileRow{
		ID: id, UserID: "u1", Name: "busy.bin", SHA256: "00", Size: 1,
		Kind: "input", CreatedAt: now, ExpireAt: now - 1,
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.g.filesDir(), id)
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "held"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	time.Sleep(100 * time.Millisecond)
	if !fileRowExists(t, h.g, id) {
		t.Fatal("busy file row deleted while remove still failing")
	}
	if err := os.Remove(filepath.Join(path, "held")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "unlocked busy file not deleted on next sweep", func() bool {
		return !fileRowExists(t, h.g, id)
	})
}

func insertUnreleasedCall(t *testing.T, g *Gateway, now time.Time) string {
	t.Helper()
	leaseID := "l_retentionkeep00000000000001"
	callID := "c_retentionkeep00000000000001"
	exp := now.Add(30 * 24 * time.Hour).Unix()
	if _, err := g.db.Exec(
		`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?,?,?,?,?,?)`,
		leaseID, "mac1", "t_keep", 3600, now.Unix(), exp,
	); err != nil {
		t.Fatal(err)
	}
	if err := g.insertCall(callRow{
		TokenID: "t_keep", CallID: callID, ParamsHash: "x",
		LeaseID: leaseID, Device: "mac1", Resource: "echo", Tool: "echo",
		Params: `{}`, Status: proto.CallSucceeded,
	}); err != nil {
		t.Fatal(err)
	}
	return callID
}

func acquireEcho(t *testing.T, h *harness, agent string) string {
	t.Helper()
	raw := h.do(t, agent, "POST", "/v1/leases", map[string]any{
		"device": "mac1", "resource": "echo", "ttl_seconds": 3600,
	}, http.StatusOK)
	var lo struct {
		LeaseID string `json:"lease_id"`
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
