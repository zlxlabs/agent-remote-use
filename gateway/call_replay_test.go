package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// countInv 上游桩：计数调用次数并记录最近一次收到的 params（上游边界
// payload），结果固定。
type countInv struct {
	calls atomic.Int32
	mu    sync.Mutex
	last  []byte
}

func (c *countInv) Invoke(tool string, params []byte) ([]byte, error) {
	c.calls.Add(1)
	c.mu.Lock()
	c.last = append([]byte(nil), params...)
	c.mu.Unlock()
	return []byte(`{"tool":"` + tool + `"}`), nil
}

func (c *countInv) lastParams() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// startGatewayAt 在既有数据目录上开网关（重启场景：同一目录不重复 Init），
// 带真实 HTTP 监听；关闭由 t.Cleanup 收口。
func startGatewayAt(t *testing.T, dir string) *harness {
	t.Helper()
	g, err := Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: g.Handler()}
	go func() { _ = srv.Serve(ln) }()
	h := &harness{g: g, url: "http://" + ln.Addr().String(), srv: srv, dir: dir}
	t.Cleanup(func() { closeGateway(t, h) })
	return h
}

// closeGateway 停 HTTP、断开节点会话并等退出链收敛后关库（与 harness cleanup
// 同序：先断会话再关库，避免退出链写库撞上已关闭的连接池）。幂等：h.g 置 nil。
func closeGateway(t *testing.T, h *harness) {
	t.Helper()
	if h.g == nil {
		return
	}
	_ = h.srv.Close()
	h.g.mu.Lock()
	sessions := make([]*wsSession, 0, len(h.g.conns))
	for _, s := range h.g.conns {
		sessions = append(sessions, s)
	}
	h.g.mu.Unlock()
	for _, s := range sessions {
		s.close("test done")
	}
	for i := 0; i < 500; i++ {
		h.g.mu.Lock()
		empty := len(h.g.conns) == 0
		h.g.mu.Unlock()
		if empty {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if err := h.g.Close(); err != nil {
		t.Fatal(err)
	}
	h.g = nil
}

func runNodeAdapters(t *testing.T, h *harness, tok string, adapters map[string]node.Invoker) context.CancelFunc {
	t.Helper()
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{
		GatewayURL: h.url, Token: tok, Device: "mac1",
		AllowExec: true, DataDir: t.TempDir(),
		Adapters: testInvokersWithDeclarations(h.g, adapters), Connected: connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not connect")
	}
	return cancel
}

func callBody(callID, leaseID, resource, tool string, params json.RawMessage) map[string]any {
	return map[string]any{"call_id": callID, "lease_id": leaseID, "resource": resource, "tool": tool, "params": params}
}

func wantConflict(t *testing.T, raw []byte, legacy bool) {
	t.Helper()
	var pe proto.Error
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatal(err, string(raw))
	}
	if pe.Code != proto.CALL_ID_CONFLICT {
		t.Fatalf("want CALL_ID_CONFLICT got %s (%s)", pe.Code, raw)
	}
	// v2 行冲突是「请求不同」；旧行冲突必须点名 legacy fingerprint 引导用 call result。
	if legacy != strings.Contains(pe.Message, "legacy fingerprint") {
		t.Fatalf("conflict message %q does not match legacy=%v", pe.Message, legacy)
	}
}

// #50：调用去重身份脱离审计打码。身份 = 持久审计密钥对长度分隔的
// lease/resource/tool/原始 params 的 HMAC（v2: 前缀）。真实 HTTP 接受含
// secret 的 exec 与含 script 的 ego 调用后，同库重启网关、节点不重连：
// 相同请求返回原状态，不同 secret/script 报 CALL_ID_CONFLICT；节点换声明
// 重连后旧调用身份不变、不再下发；落库字节不含明文。把重放改回
// auditParams、身份改成无密钥哈希或换非持久密钥都会红。
func TestCallIdentitySurvivesRestartAndDeclarationChange(t *testing.T) {
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := startGatewayAt(t, dir)
	h.admin = admin
	agent := h.createAgentWithCaps(t, "exec", "mac1:desktop:agent-desktop", "mac1:exec", "mac1:browser:ego:work")
	nodeTok := h.addDevice(t, "mac1")
	execInv, egoInv := &countInv{}, &countInv{}
	cancelNode := runNodeAdapters(t, h, nodeTok, map[string]node.Invoker{"exec": execInv, "browser:ego:work": egoInv, "desktop:agent-desktop": nopInvoker{}})

	var lo struct {
		LeaseID string `json:"lease"`
	}
	_ = json.Unmarshal(h.do(t, agent, "POST", "/v1/leases", map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop", "exec", "browser:ego:work"}}, http.StatusOK), &lo)
	execParams := json.RawMessage(`{"argv":["tool","--flag"],"secrets":{"TOKEN":"sekret-exec-plain"}}`)
	egoParams := json.RawMessage(`{"script":"print('sekret-ego-plain')"}`)
	execRaw := h.do(t, agent, "POST", "/v1/calls", callBody("c_exec", lo.LeaseID, "exec", "exec", execParams), http.StatusOK)
	egoRaw := h.do(t, agent, "POST", "/v1/calls", callBody("c_ego", lo.LeaseID, "browser:ego:work", "run_script", egoParams), http.StatusOK)
	var first struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(execRaw, &first); err != nil || first.Status != proto.CallSucceeded {
		t.Fatalf("first exec call status=%s err=%v raw=%s", first.Status, err, execRaw)
	}
	// 跨边界：节点适配器收到的是原始 params（明文 secret 在 WS 下发链路上，
	// 不在打码链路上）；节点收到恰好一次。
	if !bytes.Contains(execInv.lastParams(), []byte("sekret-exec-plain")) {
		t.Fatalf("node adapter did not receive raw params: %s", execInv.lastParams())
	}
	if execInv.calls.Load() != 1 || egoInv.calls.Load() != 1 {
		t.Fatalf("invokes exec=%d ego=%d, want 1/1", execInv.calls.Load(), egoInv.calls.Load())
	}
	tid, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	rowExec, err := h.g.getCall(tid.tokenID, "c_exec")
	if err != nil || rowExec == nil {
		t.Fatalf("exec row missing: %v", err)
	}
	rowEgo, err := h.g.getCall(tid.tokenID, "c_ego")
	if err != nil || rowEgo == nil {
		t.Fatalf("ego row missing: %v", err)
	}
	// 打码只影响落库：审计字节不含 secret/script 明文。
	if strings.Contains(rowExec.Params, "sekret-exec-plain") || strings.Contains(rowEgo.Params, "sekret-ego-plain") {
		t.Fatalf("audit rows keep plaintext: exec=%s ego=%s", rowExec.Params, rowEgo.Params)
	}
	if !bytes.Contains([]byte(rowEgo.Params), []byte(`"script":"hmac:`)) {
		t.Fatalf("ego script not hmac-masked in audit row: %s", rowEgo.Params)
	}

	cancelNode()
	closeGateway(t, h)
	h2 := startGatewayAt(t, dir)
	h2.admin = admin
	// 重启后节点未重连（声明为空）：相同请求必须返回原状态，不查声明、不再下发。
	gotExec := h2.do(t, agent, "POST", "/v1/calls", callBody("c_exec", lo.LeaseID, "exec", "exec", execParams), http.StatusOK)
	gotEgo := h2.do(t, agent, "POST", "/v1/calls", callBody("c_ego", lo.LeaseID, "browser:ego:work", "run_script", egoParams), http.StatusOK)
	if !bytes.Equal(bytes.TrimSpace(execRaw), bytes.TrimSpace(gotExec)) || !bytes.Equal(bytes.TrimSpace(egoRaw), bytes.TrimSpace(gotEgo)) {
		t.Fatalf("replay after restart diverged: exec %s vs %s, ego %s vs %s", execRaw, gotExec, egoRaw, gotEgo)
	}
	// #344-2：保留租约号和请求身份，只换成非空的错误 secret，进入已有
	// call_id 的重放分支；裸租约号只会测到该分支之前的格式检查。
	denied := h2.do(t, agent, "POST", "/v1/calls", callBody("c_exec", leaseRawID(lo.LeaseID)+".wrong-secret", "exec", "exec", execParams), http.StatusUnauthorized)
	if code := errCode(t, denied); code != proto.UNAUTHORIZED {
		t.Fatalf("replay with wrong lease secret code=%s, want UNAUTHORIZED", code)
	}
	for _, v := range []struct{ callID, resource, tool, params string }{
		{"c_exec", "exec", "exec", `{"argv":["tool","--flag"],"secrets":{"TOKEN":"sekret-exec-other"}}`},
		{"c_ego", "browser:ego:work", "run_script", `{"script":"print('sekret-ego-other')"}`},
	} {
		raw := h2.do(t, agent, "POST", "/v1/calls", callBody(v.callID, lo.LeaseID, v.resource, v.tool, json.RawMessage(v.params)), http.StatusConflict)
		wantConflict(t, raw, false)
	}
	if execInv.calls.Load() != 1 || egoInv.calls.Load() != 1 {
		t.Fatalf("restart replay re-dispatched upstream: exec=%d ego=%d", execInv.calls.Load(), egoInv.calls.Load())
	}
	// 已存身份必须等于「持久审计密钥 × 原始 params」的 v2 HMAC（改无密钥
	// 哈希或换非持久密钥在此变红）。
	var keyHex string
	if err := h2.g.db.QueryRow(`SELECT value FROM gateway_state WHERE key = 'audit_key'`).Scan(&keyHex); err != nil {
		t.Fatal(err)
	}
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, key)
	for _, f := range [][]byte{[]byte(leaseRawID(lo.LeaseID)), []byte("exec"), []byte("exec"), execParams} {
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(len(f)))
		_, _ = mac.Write(l[:])
		_, _ = mac.Write(f)
	}
	rowExec2, err := h2.g.getCall(tid.tokenID, "c_exec")
	if err != nil || rowExec2 == nil {
		t.Fatal(err)
	}
	if want := "v2:" + hex.EncodeToString(mac.Sum(nil)); rowExec2.ParamsHash != want {
		t.Fatalf("stored identity %s is not the persisted-key HMAC over raw params (want %s)", rowExec2.ParamsHash, want)
	}
	// 旧行结果照常可读：call result 返回已存终态。
	if out := h2.do(t, agent, "GET", "/v1/calls/c_exec", nil, http.StatusOK); !bytes.Contains(out, []byte(proto.CallSucceeded)) {
		t.Fatalf("call result unreadable after restart: %s", out)
	}

	// 节点换声明（只挂 echo）重连：旧调用身份不变，仍返回原状态、不下发、
	// 不同请求仍按已存身份判冲突。
	echoInv := &countInv{}
	cancelEcho := runNodeAdapters(t, h2, nodeTok, map[string]node.Invoker{"echo": echoInv})
	defer cancelEcho()
	gotExec2 := h2.do(t, agent, "POST", "/v1/calls", callBody("c_exec", lo.LeaseID, "exec", "exec", execParams), http.StatusOK)
	if !bytes.Equal(bytes.TrimSpace(execRaw), bytes.TrimSpace(gotExec2)) {
		t.Fatalf("identity changed after declaration change: %s vs %s", execRaw, gotExec2)
	}
	if echoInv.calls.Load() != 0 {
		t.Fatalf("replayed call dispatched to new node: %d", echoInv.calls.Load())
	}
	raw := h2.do(t, agent, "POST", "/v1/calls", callBody("c_exec", lo.LeaseID, "exec", "exec", json.RawMessage(`{"argv":["tool","--flag"],"secrets":{"TOKEN":"sekret-exec-other"}}`)), http.StatusConflict)
	wantConflict(t, raw, false)
}

// 旧版本行（v2: 前缀之前，真实基线 1ef679b 写入形状：对打码后 params 的
// 无密钥长度分隔 SHA-256）重放时明确报 legacy fingerprint 冲突、引导用
// call result；不写兼容重算分支，旧行结果照常可读。
func TestLegacyFingerprintRowReplayConflicts(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:browser:ego:work")
	// 种子行挂在真租约上：句柄校验在重放判定之前（#215）。
	h.addDevice(t, "mac1")
	h.declareResources(t, "mac1", "browser:ego:work")
	setOnline(t, h, "mac1")
	acquired := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "browser:ego:work"}, http.StatusOK))
	legacyLease := leaseRawID(acquired)
	tid, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	// 基线形状：ego run_script 的 script 已被打码成 hmac:… 后整体落库。
	params := `{"script":"` + auditHMAC(h.g.auditSecretKey(), "print('x')") + `"}`
	sum := sha256.New()
	for _, f := range [][]byte{[]byte(legacyLease), []byte("browser:ego:work"), []byte("run_script"), []byte(params)} {
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(len(f)))
		_, _ = sum.Write(l[:])
		_, _ = sum.Write(f)
	}
	if err := h.g.insertCall(callRow{
		TokenID: tid.tokenID, CallID: "c_legacy", DispatchID: "d_legacy",
		ParamsHash: hex.EncodeToString(sum.Sum(nil)),
		LeaseID:    legacyLease, Device: "mac1", Resource: "browser:ego:work", Tool: "run_script",
		Params: params, Status: proto.CallRunning,
	}); err != nil {
		t.Fatal(err)
	}
	// 真实行形状：结果由 finish 路径条件落库，insertCall 不写 result 列。
	accepted, updated, err := h.g.persistCallResult("mac1", proto.WSMessage{DispatchID: "d_legacy", Status: proto.CallSucceeded, Result: json.RawMessage(`{"done":true}`)})
	if err != nil || !accepted || !updated {
		t.Fatalf("seed legacy result: updated=%v err=%v", updated, err)
	}
	raw := h.do(t, agent, "POST", "/v1/calls", callBody("c_legacy", acquired, "browser:ego:work", "run_script", json.RawMessage(`{"script":"print('x')"}`)), http.StatusConflict)
	wantConflict(t, raw, true)
	if out := h.do(t, agent, "GET", "/v1/calls/c_legacy", nil, http.StatusOK); !bytes.Contains(out, []byte(`"done":true`)) {
		t.Fatalf("legacy row call result unreadable: %s", out)
	}
}

// 持锁二次命中与锁外首次命中必须同一句柄校验。两个同 call_id 请求在首次
// 查询未命中后停在加锁前，第三个请求先插入；错误 secret 的那个接着走二次
// 命中时必须 401，不能拿到已存结果。正确 secret 的那个仍重放原响应，且
// 不再下发。删掉二次命中对 replayAuthorizedCall 的调用、改回直接 replayCall
// 时，错误 secret 会拿到 200 SUCCEEDED。
func TestSecondLookupReplayRequiresLeaseHandle(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	nodeTok := h.addDevice(t, "mac1")
	inv := &countInv{}
	cancelNode := runNodeAdapters(t, h, nodeTok, map[string]node.Invoker{"echo": inv})
	defer cancelNode()

	var acquired struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(h.do(t, agent, "POST", "/v1/leases", map[string]string{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK), &acquired); err != nil {
		t.Fatal(err)
	}
	tid, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	params := json.RawMessage(`{"message":"second-lookup-marker"}`)
	bodyFor := func(handle string) map[string]any {
		return callBody("c_relookup", handle, "echo", "echo", params)
	}

	var pauseMu sync.Mutex
	pauseCond := sync.NewCond(&pauseMu)
	parked := 0
	releasePause := false
	var sawNil atomic.Int32
	var badFirst atomic.Bool
	setCallRelookupPause(func(first *callRow) {
		pauseMu.Lock()
		defer pauseMu.Unlock()
		if parked >= 2 {
			return
		}
		if first == nil {
			sawNil.Add(1)
		} else {
			badFirst.Store(true)
		}
		parked++
		pauseCond.Broadcast()
		for !releasePause {
			pauseCond.Wait()
		}
	})
	t.Cleanup(func() {
		setCallRelookupPause(nil)
		pauseMu.Lock()
		releasePause = true
		pauseCond.Broadcast()
		pauseMu.Unlock()
	})

	type callHTTP struct {
		status int
		body   []byte
		err    error
	}
	post := func(handle string) callHTTP {
		b, err := json.Marshal(bodyFor(handle))
		if err != nil {
			return callHTTP{err: err}
		}
		req, err := http.NewRequest(http.MethodPost, h.url+"/v1/calls", bytes.NewReader(b))
		if err != nil {
			return callHTTP{err: err}
		}
		req.Header.Set("Authorization", "Bearer "+agent)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
		if err != nil {
			return callHTTP{err: err}
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return callHTTP{err: err}
		}
		return callHTTP{status: resp.StatusCode, body: raw}
	}
	wrongCh := make(chan callHTTP, 1)
	rightCh := make(chan callHTTP, 1)
	go func() { wrongCh <- post(leaseRawID(acquired.LeaseID) + ".wrong-secret") }()
	go func() { rightCh <- post(acquired.LeaseID) }()

	pauseMu.Lock()
	for parked < 2 {
		pauseCond.Wait()
	}
	pauseMu.Unlock()
	if badFirst.Load() || sawNil.Load() != 2 {
		t.Fatalf("pause did not observe two first-lookup misses: nil=%d bad=%v", sawNil.Load(), badFirst.Load())
	}
	if row, err := h.g.getCall(tid.tokenID, "c_relookup"); err != nil || row != nil {
		t.Fatalf("call row visible while both requests are paused before the lock: row=%v err=%v", row, err)
	}

	first := h.do(t, agent, "POST", "/v1/calls", bodyFor(acquired.LeaseID), http.StatusOK)
	var inserted struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(first, &inserted); err != nil || inserted.Status != proto.CallSucceeded {
		t.Fatalf("inserter status=%s err=%v body=%s", inserted.Status, err, first)
	}
	row, err := h.g.getCall(tid.tokenID, "c_relookup")
	if err != nil || row == nil || row.Status != proto.CallSucceeded {
		t.Fatalf("inserted row before release: %+v err=%v", row, err)
	}
	select {
	case got := <-wrongCh:
		t.Fatalf("wrong-secret request finished before relookup release: %+v", got)
	default:
	}
	select {
	case got := <-rightCh:
		t.Fatalf("correct-secret relookup finished before release: %+v", got)
	default:
	}

	pauseMu.Lock()
	releasePause = true
	pauseCond.Broadcast()
	pauseMu.Unlock()

	wrong := <-wrongCh
	right := <-rightCh
	if wrong.err != nil || right.err != nil {
		t.Fatalf("paused calls: wrong=%v right=%v", wrong.err, right.err)
	}
	if wrong.status != http.StatusUnauthorized {
		t.Fatalf("second lookup with wrong lease secret: status=%d body=%s, want 401 and not the replayed call", wrong.status, wrong.body)
	}
	if code := errCode(t, wrong.body); code != proto.UNAUTHORIZED {
		t.Fatalf("wrong secret code=%s, want UNAUTHORIZED", code)
	}
	if bytes.Contains(wrong.body, []byte(proto.CallSucceeded)) || bytes.Contains(wrong.body, []byte(`"result"`)) {
		t.Fatalf("wrong secret returned the stored call: %s", wrong.body)
	}
	if right.status != http.StatusOK || !bytes.Equal(bytes.TrimSpace(first), bytes.TrimSpace(right.body)) {
		t.Fatalf("correct secret on second lookup did not replay: status=%d first=%s second=%s", right.status, first, right.body)
	}
	if inv.calls.Load() != 1 {
		t.Fatalf("relookup dispatched upstream again: %d", inv.calls.Load())
	}
}

func setCallRelookupPause(hook func(*callRow)) {
	callRelookupPauseMu.Lock()
	callRelookupPause = hook
	callRelookupPauseMu.Unlock()
}
