package gateway

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// routes_file 的产物/结果回传：租约校验与入库必须在同一把锁内完成——
// 校验通过后、入库前租约可能已被释放/回收，入库前不复核会把产物挂到
// 不再持有该资源的租约上。改坏 routes_file.go 的复核时机会红。
func TestNodeArtifactPutRevalidatesLeaseBeforeInsert(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:desktop:agent-desktop")
	l := h.insertLeaseForToken(t, agent, "mac1", "desktop:agent-desktop")
	nodeID, err := h.g.lookupToken(nodeTok)
	if err != nil {
		t.Fatal(err)
	}

	// 请求体用管道控制暂停点：先写一半让首次校验通过、进入内容写盘，
	// 期间释放租约，再关管道让处理继续到入库。
	pr, pw := io.Pipe()
	req := httptest.NewRequest("POST", "/v1/node/files?lease="+l.ID+"&resource=desktop:agent-desktop&name=a.bin", pr)
	req.ContentLength = 8
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleNodeFilePut(h.g, nodeID, rec, req)
	}()
	if _, err := pw.Write([]byte("half")); err != nil {
		t.Fatal(err)
	}
	now := h.g.clock.Now().UTC()
	l2, err := h.g.getLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := lease.ReleaseResource(now, l2, "desktop:agent-desktop")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.saveReleased(out); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	<-done

	if rec.Code == 200 {
		t.Fatalf("artifact insert after lease release must fail, got %d (%s)", rec.Code, rec.Body.String())
	}
	// files 表里不得留下这次产物行。
	rows, err := h.g.listFilesByLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("artifact must not be inserted after the lease released its resource, got %d rows", len(rows))
	}
}

// 大结果回传同样在入库锁内复核调用租约仍持有资源。
func TestNodeResultPutRevalidatesLeaseBeforeInsert(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	l := h.insertLeaseForToken(t, agent, "mac1", "echo")
	tok, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	row := callRow{
		TokenID: tok.tokenID, CallID: "c_res", DispatchID: "d_res", ParamsHash: "h",
		LeaseID: l.ID, Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallRunning,
	}
	if err := h.g.insertCall(row); err != nil {
		t.Fatal(err)
	}
	nodeID, err := h.g.lookupToken(nodeTok)
	if err != nil {
		t.Fatal(err)
	}

	pr, pw := io.Pipe()
	req := httptest.NewRequest("POST", "/v1/node/results?call_id=c_res", pr)
	req.ContentLength = 8
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleNodeResultPut(h.g, nodeID, rec, req)
	}()
	if _, err := pw.Write([]byte("half")); err != nil {
		t.Fatal(err)
	}
	now := h.g.clock.Now().UTC()
	l2, err := h.g.getLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := lease.ReleaseResource(now, l2, "echo")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.saveReleased(out); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	<-done

	if rec.Code == 200 {
		t.Fatalf("result insert after lease release must fail, got %d (%s)", rec.Code, rec.Body.String())
	}
	rows, err := h.g.listFilesByLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("result file must not be inserted after the lease released its resource, got %d rows", len(rows))
	}
}
