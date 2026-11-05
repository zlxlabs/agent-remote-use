package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// expandResultFile 的引用校验（PR #8 收口）：result_file 只展开归属同一 User
// 的文件（call/token/User 一致即可展开），跨 User 引用原样保留文件 ID 不展开，
// 防止上游输出构造引用读取他人文件；超过 16 MiB 的文件同样不整读、返回引用。
// 改坏 file.go 的展开校验会红。
func TestExpandResultFileRequiresSameUser(t *testing.T) {
	h := startGateway(t)
	mkAgent := func(user string) string {
		t.Helper()
		raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
			"kind": proto.KindAgent, "user": user, "resources": "mac1:echo",
		}, http.StatusOK)
		var out struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out.Token
	}
	u1 := mkAgent("u1")
	u2 := mkAgent("u2")
	tok1, err := h.g.lookupToken(u1)
	if err != nil {
		t.Fatal(err)
	}
	tok2, err := h.g.lookupToken(u2)
	if err != nil {
		t.Fatal(err)
	}

	// u1 名下的结果文件（kind=result，正常由节点结果回传建立）。
	now := h.g.clock.Now().Unix()
	sha, size, err := h.g.writeFileContent("f_secret", strings.NewReader(`{"secret":"SECRET-PAYLOAD"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.insertFile(fileRow{
		ID: "f_secret", UserID: tok1.user, Name: "big.bin", SHA256: sha, Size: size,
		Device: "mac1", Resource: "echo", LeaseID: "L1", Kind: "result",
		CreatedAt: now, ExpireAt: now + 3600,
	}); err != nil {
		t.Fatal(err)
	}
	insertCallRow := func(tokenID, callID string) {
		t.Helper()
		row := callRow{
			TokenID: tokenID, CallID: callID, DispatchID: "d_" + callID, ParamsHash: "h",
			LeaseID: "L1", Device: "mac1", Resource: "echo", Tool: "echo",
			Params: "{}", Status: proto.CallRunning,
		}
		if err := h.g.insertCall(row); err != nil {
			t.Fatal(err)
		}
		// insertCall 不写 result 列，结果经 updateCall 落库（finishCall 同路径）。
		if err := h.g.updateCall(tokenID, callID, proto.CallSucceeded, `{"result_file":"f_secret"}`, ""); err != nil {
			t.Fatal(err)
		}
	}
	insertCallRow(tok2.tokenID, "c_steal")
	insertCallRow(tok1.tokenID, "c_own")

	// 跨 User 引用：u2 拿到的是引用本身，不含 u1 的文件内容。
	raw := h.do(t, u2, "GET", "/v1/calls/c_steal", nil, http.StatusOK)
	if bytes.Contains(raw, []byte("SECRET-PAYLOAD")) {
		t.Fatalf("cross-user result_file must not be expanded, got %s", raw)
	}
	if !bytes.Contains(raw, []byte("f_secret")) {
		t.Fatalf("cross-user reference must be preserved as the file id, got %s", raw)
	}
	// 同 User 引用照常展开。
	raw = h.do(t, u1, "GET", "/v1/calls/c_own", nil, http.StatusOK)
	if !bytes.Contains(raw, []byte("SECRET-PAYLOAD")) {
		t.Fatalf("same-user result_file must be expanded, got %s", raw)
	}
}

// 超过 16 MiB 的结果文件不整读：响应保留 result_file 引用。
func TestExpandResultFileSizeCap(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	tok, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	now := h.g.clock.Now().Unix()
	sha, _, err := h.g.writeFileContent("f_huge", strings.NewReader(`{"blob":"TINY-ON-DISK"}`))
	if err != nil {
		t.Fatal(err)
	}
	// 行声明 size 超 WS 单条上限（模拟真实超限文件），内容不需要真写 16 MiB：
	// 实现按行上的 size 先判再读，超限不触达内容。
	if err := h.g.insertFile(fileRow{
		ID: "f_huge", UserID: tok.user, Name: "huge.bin", SHA256: sha, Size: proto.MaxWSMessage + 1,
		Device: "mac1", Resource: "echo", LeaseID: "L1", Kind: "result",
		CreatedAt: now, ExpireAt: now + 3600,
	}); err != nil {
		t.Fatal(err)
	}
	row := callRow{
		TokenID: tok.tokenID, CallID: "c_huge", DispatchID: "d_huge", ParamsHash: "h",
		LeaseID: "L1", Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallRunning,
	}
	if err := h.g.insertCall(row); err != nil {
		t.Fatal(err)
	}
	// insertCall 不写 result 列，结果经 updateCall 落库（finishCall 同路径）。
	if err := h.g.updateCall(tok.tokenID, "c_huge", proto.CallSucceeded, `{"result_file":"f_huge"}`, ""); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, agent, "GET", "/v1/calls/c_huge", nil, http.StatusOK)
	if bytes.Contains(raw, []byte("TINY-ON-DISK")) {
		t.Fatalf("oversize result_file must not be read into the response, got %s", raw)
	}
	if !bytes.Contains(raw, []byte("f_huge")) {
		t.Fatalf("oversize result_file must stay as the reference, got %s", raw)
	}
}
