package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 产物与结果的保留期锚定租约结束（PR #8 收口）：ExpireAt = 租约结束 + 7 天，
// 与证据导出窗口一致，而不是写入时 + 7 天。
// 改坏 routes_file.go 的 ExpireAt 锚点会红。
func TestArtifactRetentionAnchoredToLeaseEnd(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:desktop:agent-desktop")
	l := h.insertLeaseForToken(t, agent, "mac1", "desktop:agent-desktop")
	// 把租约到期推到未来更远处，让「租约结束 + 7 天」明显晚于「写入 + 7 天」。
	l.ExpiresAt = h.g.clock.Now().UTC().Add(30 * 24 * time.Hour)
	if err := h.g.updateLeaseTimes(l); err != nil {
		t.Fatal(err)
	}
	seedUploadCall(t, h, l.ID, "desktop:agent-desktop", "c_art", "d_art")
	q := "/v1/node/files?dispatch_id=d_art&name=app.bin"
	raw := h.doNodeUpload(t, nodeTok, q, []byte("artifact-bytes"))
	var out proto.FilePutResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	f, err := h.g.getFile(out.FileID)
	if err != nil {
		t.Fatal(err)
	}
	want := l.ExpiresAt.Unix() + int64(proto.ArtifactRetention/time.Second)
	if f.ExpireAt != want {
		t.Fatalf("artifact expire_at=%d want lease-end+7d=%d", f.ExpireAt, want)
	}
	// 写入时刻 + 7 天 早于 租约结束 + 7 天：确认锚点确实从租约结束起算。
	if f.ExpireAt <= h.g.clock.Now().Unix()+int64(proto.ArtifactRetention/time.Second) {
		t.Fatalf("expire_at %d not anchored past lease end", f.ExpireAt)
	}
}

// seedUploadCall 为非派发测试准备节点可以上传的真实调用行。
func seedUploadCall(t *testing.T, h *harness, leaseID, resource, callID, dispatchID string) {
	t.Helper()
	l, err := h.g.getLease(leaseID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.insertCall(callRow{
		TokenID: l.HolderTokenID, CallID: callID, DispatchID: dispatchID, ParamsHash: "test",
		LeaseID: l.ID, Device: l.Device, Resource: resource, Tool: resource,
		Params: "{}", Status: proto.CallRunning,
	}); err != nil {
		t.Fatal(err)
	}
}

// doNodeUpload 以节点令牌上传字节（产物/结果回传的公共辅助）。
func (h *harness) doNodeUpload(t *testing.T, nodeTok, path string, body []byte) []byte {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.url+path, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+nodeTok)
	req.ContentLength = int64(len(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw := readAll(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s status=%d body=%s", path, resp.StatusCode, raw)
	}
	return raw
}

func readAll(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// 大结果回传的保留期同样锚定租约结束（结果 kind=result）。
func TestResultRetentionAnchoredToLeaseEnd(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	nodeTok := h.addDevice(t, "mac1")
	l := h.insertLeaseForToken(t, agent, "mac1", "echo")
	// 调用行：节点按 call_id+device 定位。
	id, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	row := callRow{
		TokenID: id.tokenID, CallID: "c_res", DispatchID: "d_res", ParamsHash: "h",
		LeaseID: l.ID, Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallRunning,
	}
	if err := h.g.insertCall(row); err != nil {
		t.Fatal(err)
	}
	raw := h.doNodeUpload(t, nodeTok, "/v1/node/results?dispatch_id=d_res", []byte(strings.Repeat("R", 70<<10)))
	var out proto.FilePutResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	f, err := h.g.getFile(out.FileID)
	if err != nil {
		t.Fatal(err)
	}
	want := l.ExpiresAt.Unix() + int64(proto.ArtifactRetention/time.Second)
	if f.ExpireAt != want {
		t.Fatalf("result expire_at=%d want lease-end+7d=%d", f.ExpireAt, want)
	}
}

// reliability-evidence-expire-before-lease-end：保留期按实际租约结束时间
// 加 7 天，不用写入时的 ExpiresAt——租约续期超出写入时锚点后，产物会在
// 证据导出窗口内提前过期。租约结束（released_at 落库）时重锚。
// 改坏 store_occupancy.go updateReclaim 的重锚会红。
func TestArtifactRetentionReanchoredAtLeaseRelease(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:desktop:agent-desktop")
	l := h.insertLeaseForToken(t, agent, "mac1", "desktop:agent-desktop")
	l.ExpiresAt = h.g.clock.Now().UTC().Add(30 * 24 * time.Hour)
	if err := h.g.updateLeaseTimes(l); err != nil {
		t.Fatal(err)
	}
	seedUploadCall(t, h, l.ID, "desktop:agent-desktop", "c_art", "d_art")
	q := "/v1/node/files?dispatch_id=d_art&name=app.bin"
	raw := h.doNodeUpload(t, nodeTok, q, []byte("artifact-bytes"))
	var out proto.FilePutResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}

	// 租约提前结束：保留期必须重锚到实际结束 + 7 天。
	releaseAt := h.g.clock.Now().UTC()
	l2, err := h.g.getLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	released := lease.MarkReclaimPending(releaseAt, l2, proto.ReclaimRelease)
	if err := h.g.updateReclaim(released); err != nil {
		t.Fatal(err)
	}
	f, err := h.g.getFile(out.FileID)
	if err != nil {
		t.Fatal(err)
	}
	want := releaseAt.Unix() + int64(proto.ArtifactRetention/time.Second)
	if f.ExpireAt != want {
		t.Fatalf("artifact expire_at=%d want actual lease end+7d=%d (stale anchor expires inside the evidence window)", f.ExpireAt, want)
	}
}
