package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// result_file 引用只在文件是节点为本次调用上传的结果文件时展开（issue #15
// 网关部分）：kind=result、call_id 绑定本调用、user 同为调用者，三者缺一
// 都只是上游输出里的普通内容，原样返回、不读文件。旧「同 User 即展开」的
// 近似判断已删；恢复按 User 判断或丢绑定条件会红。
func TestResultFileRefRequiresCallBinding(t *testing.T) {
	t.Parallel()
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

	// u1 名下的结果文件（kind=result，绑定调用 c_own：/v1/node/results 上传时建立）。
	now := h.g.clock.Now().Unix()
	sha, size, err := h.g.writeFileContent("f_secret", strings.NewReader(`{"secret":"SECRET-PAYLOAD"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.insertFile(fileRow{
		ID: "f_secret", UserID: tok1.user, Name: "big.bin", SHA256: sha, Size: size,
		Device: "mac1", Resource: "echo", LeaseID: "L1", CallID: "c_own", Kind: "result",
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
		persistResultFileFixture(t, h, row.DispatchID, "f_secret")
	}
	insertCallRow(tok2.tokenID, "c_steal")
	insertCallRow(tok1.tokenID, "c_own")
	// 同 User 但绑定到别的调用（上游输出引用自己另一个调用的结果文件）。
	insertCallRow(tok1.tokenID, "c_other")

	// 跨 User 引用：u2 拿到的是引用本身，不含 u1 的文件内容。
	raw := h.do(t, u2, "GET", "/v1/calls/c_steal", nil, http.StatusOK)
	if bytes.Contains(raw, []byte("SECRET-PAYLOAD")) {
		t.Fatalf("cross-user result_file must not be expanded, got %s", raw)
	}
	if !bytes.Contains(raw, []byte("f_secret")) {
		t.Fatalf("cross-user reference must be preserved as the file id, got %s", raw)
	}
	// 同 User 但别的调用的引用：同样是普通结果，原样返回。
	raw = h.do(t, u1, "GET", "/v1/calls/c_other", nil, http.StatusOK)
	if bytes.Contains(raw, []byte("SECRET-PAYLOAD")) {
		t.Fatalf("same-user reference to another call's file must not be expanded, got %s", raw)
	}
	if !bytes.Contains(raw, []byte("f_secret")) {
		t.Fatalf("unbound reference must be preserved as the file id, got %s", raw)
	}
	// 绑定成立的引用照常展开。
	raw = h.do(t, u1, "GET", "/v1/calls/c_own", nil, http.StatusOK)
	if !bytes.Contains(raw, []byte("SECRET-PAYLOAD")) {
		t.Fatalf("bound result_file must be expanded, got %s", raw)
	}
}

func persistResultFileFixture(t *testing.T, h *harness, dispatchID, fileID string) {
	t.Helper()
	msg := proto.WSMessage{DispatchID: dispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"result_file":"` + fileID + `"}`)}
	if accepted, updated, err := h.g.persistCallResult("mac1", msg); !accepted || !updated || err != nil {
		t.Fatalf("persist result file: accepted=%v updated=%v err=%v", accepted, updated, err)
	}
}

// 超过 16 MiB 的结果文件不整读：status 保持真实终态，result 保留引用，
// 响应顶层给 result_file 与 too_large。
func TestExpandResultFileSizeCap(t *testing.T) {
	t.Parallel()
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
		Device: "mac1", Resource: "echo", LeaseID: "L1", CallID: "c_huge", Kind: "result",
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
	// insertCall 不写 result 列，结果经节点回报路径落库。
	persistResultFileFixture(t, h, "d_huge", "f_huge")
	raw := h.do(t, agent, "GET", "/v1/calls/c_huge", nil, http.StatusOK)
	if bytes.Contains(raw, []byte("TINY-ON-DISK")) {
		t.Fatalf("oversize result_file must not be read into the response, got %s", raw)
	}
	if !bytes.Contains(raw, []byte("f_huge")) {
		t.Fatalf("oversize result_file must stay as the reference, got %s", raw)
	}
	var v callRespView
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal: %v raw=%s", err, raw)
	}
	if v.Status != proto.CallSucceeded || v.ResultFile != "f_huge" || v.ResultError != "too_large" {
		t.Fatalf("oversize response must keep status and carry top-level result_file/too_large, got status=%s result_file=%q result_error=%q", v.Status, v.ResultFile, v.ResultError)
	}
}

// fakeUpstream 是挂在真实节点上的假上游：Invoke 原样返回预置字节，模拟上游
// 输出构造 {"result_file":"<id>"} 引用或超大结果的真实链路。
type fakeUpstream struct {
	mu  sync.Mutex
	out []byte
}

func (f *fakeUpstream) Decl() proto.AdapterDecl { return (&echo.Adapter{}).Decl() }

func (f *fakeUpstream) setOut(b []byte) { f.mu.Lock(); defer f.mu.Unlock(); f.out = b }

func (f *fakeUpstream) Invoke(tool string, params []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.out == nil {
		return nil, proto.NewError(proto.INTERNAL, "fake upstream has no canned output")
	}
	return append([]byte(nil), f.out...), nil
}

// callRespView 是调用响应 JSON 的顶层形状（含大结果引用绑定新增的
// result_file / result_error 字段）。
type callRespView struct {
	CallID      string          `json:"call_id"`
	Status      string          `json:"status"`
	Result      json.RawMessage `json:"result"`
	Error       string          `json:"error"`
	ResultFile  string          `json:"result_file"`
	ResultError string          `json:"result_error"`
}

// fakeEchoFixture 起网关 + 挂假上游的真实节点 + u1 的 mac1:echo 租约，
// 返回节点令牌供结果回传线格式使用。
func fakeEchoFixture(t *testing.T, inv *fakeUpstream) (*harness, string, string, string) {
	t.Helper()
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	nodeTok := h.addDevice(t, "mac1")
	startNodeInvoker(t, h, "mac1", nodeTok, inv)
	leaseRaw := acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var lo struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &lo); err != nil {
		t.Fatal(err)
	}
	return h, agent, nodeTok, lo.LeaseID
}

// postEchoCall 同步发起一次 echo 工具调用并返回响应字节。
func postEchoCall(t *testing.T, h *harness, agent, leaseID, callID, params string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"call_id": callID, "lease_id": leaseID, "resource": "echo", "tool": "echo",
		"params": json.RawMessage(params),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, h.url+"/v1/calls", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+agent)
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
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/calls status=%d want=200 body=%s", resp.StatusCode, raw)
	}
	return raw
}

// 大结果经真实节点（echo 适配器、结果超 64 KiB 落文件存储）交付：首次响应、
// 重复提交、aru call result 三个入口走同一投影，内容与顶层字段完全一致，
// 正常展开时不带 result_file/result_error。恢复任一入口的独立展开会红。
func TestLargeResultThreeEntriesAgree(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	payload := bytes.Repeat([]byte("R"), 128<<10)
	params := `{"message":"` + string(payload) + `"}`
	wantResult := `{"tool":"echo","params":` + params + `}`
	callID, err := proto.NewID("c_")
	if err != nil {
		t.Fatal(err)
	}
	firstRaw := postEchoCall(t, h.harness, h.agent, h.lease, callID, params)
	var first callRespView
	if err := json.Unmarshal(firstRaw, &first); err != nil {
		t.Fatalf("unmarshal first response: %v", err)
	}
	if first.Status != proto.CallSucceeded || first.Error != "" {
		t.Fatalf("first response status=%s error=%q", first.Status, first.Error)
	}
	if !bytes.Equal(bytes.TrimSpace(first.Result), []byte(wantResult)) {
		t.Fatalf("first response result len=%d want=%d (echo payload must be expanded in place)", len(first.Result), len(wantResult))
	}
	if first.ResultFile != "" || first.ResultError != "" {
		t.Fatalf("first response top-level result_file=%q result_error=%q, want empty on normal expand", first.ResultFile, first.ResultError)
	}
	// 重复提交（replay）：同一入口投影，不重新执行。
	replayRaw := postEchoCall(t, h.harness, h.agent, h.lease, callID, params)
	var replay callRespView
	if err := json.Unmarshal(replayRaw, &replay); err != nil {
		t.Fatalf("unmarshal replay response: %v", err)
	}
	if !bytes.Equal(bytes.TrimSpace(replay.Result), bytes.TrimSpace(first.Result)) {
		t.Fatalf("replay result len=%d differs from first response len=%d", len(replay.Result), len(first.Result))
	}
	if replay.ResultFile != first.ResultFile || replay.ResultError != first.ResultError {
		t.Fatalf("replay top-level result_file=%q result_error=%q, first=%q/%q", replay.ResultFile, replay.ResultError, first.ResultFile, first.ResultError)
	}
	// aru call result（GET）：同一投影。
	getRaw := h.do(t, h.agent, "GET", "/v1/calls/"+callID, nil, http.StatusOK)
	var got callRespView
	if err := json.Unmarshal(getRaw, &got); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	if !bytes.Equal(bytes.TrimSpace(got.Result), bytes.TrimSpace(first.Result)) {
		t.Fatalf("call result len=%d differs from first response len=%d", len(got.Result), len(first.Result))
	}
	if got.ResultFile != first.ResultFile || got.ResultError != first.ResultError {
		t.Fatalf("call result top-level result_file=%q result_error=%q, first=%q/%q", got.ResultFile, got.ResultError, first.ResultFile, first.ResultError)
	}
}

// 上游伪造的 {"result_file":"<id>"} 引用只是普通结果：不是节点为本次调用上传
// 的结果文件时原样返回、不读文件、响应不带 result_file/result_error 顶层字段。
// 覆盖：别的调用的结果文件（含磁盘内容已删，证明没读文件）、kind=output 的
// 产物文件。恢复按 User 判断（同 User 即展开）或任何独立展开入口会红。
func TestForgedResultFileRefNotExpanded(t *testing.T) {
	t.Parallel()
	fake := &fakeUpstream{}
	h, agent, nodeTok, leaseID := fakeEchoFixture(t, fake)
	// 本调用的真实结果文件 c_callA：按节点回传线格式经真实 HTTP 上传并落库
	// 后的结果回报把文件 ID 写入调用行；绑定关系由上传入口建立。
	var tid string
	if err := h.g.db.QueryRow(`SELECT id FROM tokens WHERE hash = ?`, hashToken(agent)).Scan(&tid); err != nil {
		t.Fatal(err)
	}
	fp := callFingerprint(h.g.auditSecretKey(), leaseRawID(leaseID), "echo", "echo", []byte(`{}`))
	if err := h.g.insertCall(callRow{
		TokenID: tid, CallID: "c_callA", DispatchID: "d_callA", ParamsHash: fp,
		LeaseID: leaseRawID(leaseID), Device: "mac1", Resource: "echo", Tool: "echo",
		Params: `{}`, Status: proto.CallRunning,
	}); err != nil {
		t.Fatal(err)
	}
	q := url.Values{}
	q.Set("dispatch_id", "d_callA")
	_, raw := h.doRaw(t, nodeTok, "POST", "/v1/node/results?"+q.Encode(), []byte(`{"owned":"A-RESULT-PAYLOAD"}`), http.StatusOK)
	var pr proto.FilePutResponse
	if err := json.Unmarshal(raw, &pr); err != nil {
		t.Fatal(err, string(raw))
	}
	persistResultFileFixture(t, h, "d_callA", pr.FileID)
	// sanity：绑定成立的引用照常展开。
	bound := h.do(t, agent, "GET", "/v1/calls/c_callA", nil, http.StatusOK)
	if !bytes.Contains(bound, []byte("A-RESULT-PAYLOAD")) {
		t.Fatalf("bound result_file must expand for its own call, got %s", bound)
	}

	assertPassThrough := func(stage string, v callRespView, fileID string) {
		t.Helper()
		if v.Status != proto.CallSucceeded || v.Error != "" {
			t.Fatalf("%s: status=%s error=%q, want SUCCEEDED with no error", stage, v.Status, v.Error)
		}
		want := `{"result_file":"` + fileID + `"}`
		if string(bytes.TrimSpace(v.Result)) != want {
			t.Fatalf("%s: forged reference must pass through untouched as %s, got %s", stage, want, v.Result)
		}
		if v.ResultFile != "" || v.ResultError != "" {
			t.Fatalf("%s: top-level result_file=%q result_error=%q, want empty for a plain result", stage, v.ResultFile, v.ResultError)
		}
	}
	forge := func(callID, fileID string) callRespView {
		t.Helper()
		fake.setOut([]byte(`{"result_file":"` + fileID + `"}`))
		var v callRespView
		if err := json.Unmarshal(postEchoCall(t, h, agent, leaseID, callID, `{"message":"x"}`), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// 1) 别的调用的结果文件（同 User）：引用原样。磁盘内容已删——读到文件
	// 会失败或展开，原样返回证明绑定判定发生在读文件之前。
	if err := h.g.removeFileContent(pr.FileID); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	v := forge("c_steal_call", pr.FileID)
	assertPassThrough("another call's result file", v, pr.FileID)
	replay := postEchoCall(t, h, agent, leaseID, "c_steal_call", `{"message":"x"}`)
	var rv callRespView
	if err := json.Unmarshal(replay, &rv); err != nil {
		t.Fatal(err)
	}
	assertPassThrough("another call's result file (replay)", rv, pr.FileID)
	getRaw := h.do(t, agent, "GET", "/v1/calls/c_steal_call", nil, http.StatusOK)
	var gv callRespView
	if err := json.Unmarshal(getRaw, &gv); err != nil {
		t.Fatal(err)
	}
	assertPassThrough("another call's result file (call result)", gv, pr.FileID)

	// 2) kind=output 的产物文件（同 User）：不是结果文件，引用原样。
	seedUploadCall(t, h, leaseRawID(leaseID), "echo", "c_art", "d_art")
	fq := url.Values{}
	fq.Set("dispatch_id", "d_art")
	fq.Set("name", "art.bin")
	_, araw := h.doRaw(t, nodeTok, "POST", "/v1/node/files?"+fq.Encode(), []byte("artifact-bytes"), http.StatusOK)
	var apr proto.FilePutResponse
	if err := json.Unmarshal(araw, &apr); err != nil {
		t.Fatal(err, string(araw))
	}
	v = forge("c_steal_out", apr.FileID)
	assertPassThrough("output artifact", v, apr.FileID)
}

// 结果超过 WS 单条上限（16 MiB）不展开：调用状态保持工具真实终态，result
// 保持引用，响应顶层明确给出 result_file 与 too_large——首次响应、重复提交、
// call result 三者一致。真节点假上游产出 16 MiB+1 的结果：节点照常上传文件
// 并回引用帧，网关按行上 size 拒绝整读。缺顶层字段或改写 status 会红。
func TestOversizeResultFileTooLarge(t *testing.T) {
	t.Parallel()
	blob := bytes.Repeat([]byte("O"), proto.MaxWSMessage+1)
	oversize := []byte(`{"blob":"` + string(blob) + `"}`)
	fake := &fakeUpstream{}
	h, agent, _, leaseID := fakeEchoFixture(t, fake)
	fake.setOut(oversize)
	callID, err := proto.NewID("c_")
	if err != nil {
		t.Fatal(err)
	}
	firstRaw := postEchoCall(t, h, agent, leaseID, callID, `{"message":"x"}`)
	var first callRespView
	if err := json.Unmarshal(firstRaw, &first); err != nil {
		t.Fatalf("unmarshal first response: %v", err)
	}
	if first.Status != proto.CallSucceeded || first.Error != "" {
		t.Fatalf("oversize delivery must not change the call outcome, got status=%s error=%q", first.Status, first.Error)
	}
	if first.ResultFile == "" || first.ResultError != "too_large" {
		t.Fatalf("first response must carry top-level result_file and too_large, got result_file=%q result_error=%q", first.ResultFile, first.ResultError)
	}
	if !bytes.Contains(bytes.TrimSpace(first.Result), []byte(first.ResultFile)) || bytes.Contains(first.Result, []byte("OOOO")) {
		t.Fatalf("oversize result must stay as the %q reference, got %d bytes of body", first.ResultFile, len(first.Result))
	}
	replayRaw := postEchoCall(t, h, agent, leaseID, callID, `{"message":"x"}`)
	var replay callRespView
	if err := json.Unmarshal(replayRaw, &replay); err != nil {
		t.Fatalf("unmarshal replay response: %v", err)
	}
	if replay.Status != first.Status || replay.ResultFile != first.ResultFile || replay.ResultError != first.ResultError ||
		!bytes.Equal(bytes.TrimSpace(replay.Result), bytes.TrimSpace(first.Result)) {
		t.Fatalf("replay must agree with first response: status=%s result_file=%q result_error=%q", replay.Status, replay.ResultFile, replay.ResultError)
	}
	getRaw := h.do(t, agent, "GET", "/v1/calls/"+callID, nil, http.StatusOK)
	var got callRespView
	if err := json.Unmarshal(getRaw, &got); err != nil {
		t.Fatalf("unmarshal call result: %v", err)
	}
	if got.Status != first.Status || got.ResultFile != first.ResultFile || got.ResultError != first.ResultError ||
		!bytes.Equal(bytes.TrimSpace(got.Result), bytes.TrimSpace(first.Result)) {
		t.Fatalf("call result must agree with first response: status=%s result_file=%q result_error=%q", got.Status, got.ResultFile, got.ResultError)
	}
}

// 结果文件丢失或读失败不改变调用结果：status 保持行上终态（工具真实成功），
// result 保持引用，响应顶层给 result_error（错误码字面量）；整个请求不得
// 变成接口错误，重复提交与 call result 一致。恢复「读失败改写终态/报接口错」
// 会红。
func TestMissingResultFileKeepsStatus(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	payload := bytes.Repeat([]byte("R"), 128<<10)
	params := `{"message":"` + string(payload) + `"}`
	callID, err := proto.NewID("c_")
	if err != nil {
		t.Fatal(err)
	}
	postEchoCall(t, h.harness, h.agent, h.lease, callID, params)
	// 行上落的是引用原文（finishCall 落库路径）。
	var stored string
	if err := h.g.db.QueryRow(`SELECT result FROM calls WHERE call_id = ?`, callID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var ref struct {
		ResultFile string `json:"result_file"`
	}
	if err := json.Unmarshal([]byte(stored), &ref); err != nil || ref.ResultFile == "" {
		t.Fatalf("large result row should store a reference, got %q", stored)
	}
	// sanity：文件在时正常展开。
	sane := h.do(t, h.agent, "GET", "/v1/calls/"+callID, nil, http.StatusOK)
	if !bytes.Contains(sane, []byte("RRRR")) {
		t.Fatalf("intact result file must expand, got %d bytes", len(sane))
	}

	expectBroken := func(stage string, wantErr string) {
		t.Helper()
		raw := h.do(t, h.agent, "GET", "/v1/calls/"+callID, nil, http.StatusOK)
		var v callRespView
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("%s: unmarshal: %v raw=%s", stage, err, raw)
		}
		if v.Status != proto.CallSucceeded {
			t.Fatalf("%s: call status must stay the stored final state, got %s", stage, v.Status)
		}
		if v.ResultError != wantErr {
			t.Fatalf("%s: result_error=%q want=%q", stage, v.ResultError, wantErr)
		}
		if string(bytes.TrimSpace(v.Result)) != stored {
			t.Fatalf("%s: result must stay as the stored reference %s, got %s", stage, stored, v.Result)
		}
	}
	// 内容文件丢失：行还在。
	if err := h.g.removeFileContent(ref.ResultFile); err != nil {
		t.Fatal(err)
	}
	expectBroken("content removed", proto.NOT_FOUND)
	replayRaw := postEchoCall(t, h.harness, h.agent, h.lease, callID, params)
	var replay callRespView
	if err := json.Unmarshal(replayRaw, &replay); err != nil {
		t.Fatalf("unmarshal replay: %v", err)
	}
	if replay.Status != proto.CallSucceeded || replay.ResultError != proto.NOT_FOUND {
		t.Fatalf("replay must agree: status=%s result_error=%q", replay.Status, replay.ResultError)
	}
	// 内容被目录替换（读失败）：文件已在丢失步骤被删，容忍不存在。
	path := filepath.Join(h.g.filesDir(), ref.ResultFile)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	expectBroken("content unreadable", proto.INTERNAL)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// 行也删除。
	if _, err := h.g.db.Exec(`DELETE FROM files WHERE id = ?`, ref.ResultFile); err != nil {
		t.Fatal(err)
	}
	expectBroken("row removed", proto.NOT_FOUND)
}
