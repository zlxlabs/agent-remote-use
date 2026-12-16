package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// stepClock 可推进的注入时钟，供保留期与清理测试用。
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func newStepClock() *stepClock           { return &stepClock{now: time.Unix(1_700_000_000, 0).UTC()} }
func (c *stepClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *stepClock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }

func startGatewayClock(t *testing.T, clock lease.Clock) *harness {
	t.Helper()
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	g, err := Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: g.Handler()}
	go func() { _ = srv.Serve(ln) }()
	h := &harness{g: g, url: "http://" + ln.Addr().String(), admin: admin, srv: srv, dir: dir}
	t.Cleanup(func() {
		_ = srv.Close()
		_ = g.Close()
	})
	return h
}

// startNodeInvoker 起一个真实节点（带临时 DataDir）并等到设备 online；
// 上游执行体由 invoker 注入（真 echo 适配器或测试假上游）。
func startNodeInvoker(t *testing.T, h *harness, device, nodeTok string, inv node.Invoker) {
	t.Helper()
	connected := make(chan struct{}, 4)
	n, err := node.New(node.Config{
		GatewayURL: h.url,
		Token:      nodeTok,
		Device:     device,
		DataDir:    t.TempDir(),
		Adapters:   map[string]node.Invoker{"echo": inv},
		Connected:  connected,
	})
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
	waitStatus(t, h, h.admin, device, proto.DeviceOnline)
}

// startFileNode 起一个真实节点（echo 适配器、带临时 DataDir，文件调用必需）并等到设备 online。
func startFileNode(t *testing.T, h *harness, device, nodeTok string) *echo.Adapter {
	t.Helper()
	ad := &echo.Adapter{}
	startNodeInvoker(t, h, device, nodeTok, ad)
	return ad
}

// doRaw 发送原始字节请求（文件流式传输不走 JSON），返回 header 与 body。
func (h *harness) doRaw(t *testing.T, token, method, path string, body []byte, wantStatus int) (http.Header, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, h.url+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status=%d want=%d body=%s", method, path, resp.StatusCode, wantStatus, raw)
	}
	return resp.Header, raw
}

// fileHarness：网关 + 在线节点 + u1 持有 mac1:echo 租约。
type fileHarness struct {
	*harness
	agent string // u1 的 agent 令牌
	node  string // mac1 的节点令牌
	lease string // acquire 返回的句柄（holder 操作用）
	// leaseID 是句柄拆出的裸租约号（查库、URL 路径、节点侧传参用）。
	leaseID string
}

func fileFixture(t *testing.T) *fileHarness {
	t.Helper()
	h := &fileHarness{harness: startGateway(t)}
	h.agent = h.createAgent(t, "mac1:echo")
	h.node = h.addDevice(t, "mac1")
	startFileNode(t, h.harness, "mac1", h.node)
	leaseRaw := acquireBody(t, h.harness, h.agent, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var lo struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &lo); err != nil {
		t.Fatal(err)
	}
	h.lease = lo.LeaseID
	h.leaseID = leaseRawID(lo.LeaseID)
	return h
}

func leaseQuery(leaseID, name string) *url.Values {
	q := url.Values{}
	q.Set("lease", leaseID)
	q.Set("name", name)
	return &q
}

func putFileBody(t *testing.T, h *harness, token, leaseID, name string, body []byte, executable bool) *url.Values {
	t.Helper()
	q := url.Values{}
	q.Set("lease", leaseID)
	q.Set("name", name)
	if executable {
		q.Set("executable", "true")
	}
	return &q
}

func putFileExpect(t *testing.T, h *harness, token, leaseID, name, body string, status int) []byte {
	t.Helper()
	q := putFileBody(t, h, token, leaseID, name, []byte(body), false)
	_, raw := h.doRaw(t, token, "POST", "/v1/files?"+q.Encode(), []byte(body), status)
	return raw
}

func putFileOK(t *testing.T, h *harness, token, leaseID, name string, body []byte) proto.FilePutResponse {
	t.Helper()
	return putFileOKExec(t, h, token, leaseID, name, body, false)
}

func putFileOKExec(t *testing.T, h *harness, token, leaseID, name string, body []byte, executable bool) proto.FilePutResponse {
	t.Helper()
	q := putFileBody(t, h, token, leaseID, name, body, executable)
	_, raw := h.doRaw(t, token, "POST", "/v1/files?"+q.Encode(), body, http.StatusOK)
	var out proto.FilePutResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	return out
}

func (h *fileHarness) user2Token(t *testing.T) string {
	t.Helper()
	raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
		"kind": proto.KindAgent, "user": "u2", "resources": "mac1:echo",
	}, http.StatusOK)
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Token
}

// fileTimedCall 用唯一 call_id 发起同步调用，返回响应字节。
func fileTimedCall(t *testing.T, gw, tok, lease, params string) []byte {
	t.Helper()
	callID, err := proto.NewID("c_")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"call_id": callID, "lease_id": lease, "resource": "echo", "tool": "echo",
		"params": json.RawMessage(params),
	})
	req, _ := http.NewRequest(http.MethodPost, gw+"/v1/calls", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return raw
}

func TestFilePutGetRoundTrip(t *testing.T) {
	h := fileFixture(t)
	content := []byte("hello-file-channel")
	put := putFileOK(t, h.harness, h.agent, h.lease, "app.zip", content)
	if put.FileID == "" || put.Size != int64(len(content)) || put.Name != "app.zip" || put.Executable {
		t.Fatalf("put response=%+v", put)
	}
	sum := sha256.Sum256(content)
	if put.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256=%s", put.SHA256)
	}
	// 文件 ID 随机不可枚举
	if !strings.HasPrefix(put.FileID, "f_") || len(put.FileID) < 20 {
		t.Fatalf("file id=%s", put.FileID)
	}
	// --executable 落库
	exe := putFileOKExec(t, h.harness, h.agent, h.lease, "run.sh", []byte("#!/bin/sh\n"), true)
	if !exe.Executable {
		t.Fatalf("executable flag lost: %+v", exe)
	}
	gotHeaders, got := h.doRaw(t, h.agent, "GET", "/v1/files/"+put.FileID+"?lease="+url.QueryEscape(h.lease), nil, http.StatusOK)
	if !bytes.Equal(got, content) {
		t.Fatalf("round trip mismatch: %q", got)
	}
	if gotHeaders.Get("X-ARU-SHA256") != put.SHA256 {
		t.Fatalf("sha header=%s", gotHeaders.Get("X-ARU-SHA256"))
	}
	if gotHeaders.Get("X-ARU-File-Name") != url.QueryEscape("app.zip") {
		t.Fatalf("name header=%s", gotHeaders.Get("X-ARU-File-Name"))
	}
}

func TestFilePutRejectsBadName(t *testing.T) {
	h := fileFixture(t)
	for _, name := range []string{"../evil", "a/b", `a\b`, "a:b", "CON", ""} {
		q := putFileBody(t, h.harness, h.agent, h.lease, name, []byte("x"), false)
		_, raw := h.doRaw(t, h.agent, "POST", "/v1/files?"+q.Encode(), []byte("x"), http.StatusBadRequest)
		if !bytes.Contains(raw, []byte(proto.INVALID_FILE_NAME)) {
			t.Fatalf("name %q: want INVALID_FILE_NAME, got %s", name, raw)
		}
	}
}

func TestFilePutRequiresHeldLease(t *testing.T) {
	h := fileFixture(t)
	other := h.createAgent(t, "mac1:echo")
	putFileExpect(t, h.harness, other, h.lease, "x.txt", "x", http.StatusUnauthorized)
	h.do(t, h.agent, "POST", "/v1/leases/release", map[string]string{"lease_id": h.lease}, http.StatusOK)
	_, rr := h.doRaw(t, h.agent, "POST", "/v1/files?"+leaseQuery(h.lease, "x.txt").Encode(), []byte("x"), http.StatusConflict)
	if !bytes.Contains(rr, []byte(proto.LEASE_EXPIRED)) {
		t.Fatalf("released lease: want LEASE_EXPIRED, got %s", rr)
	}
}

func TestFileGetAccessControl(t *testing.T) {
	h := fileFixture(t)
	pr := putFileOK(t, h.harness, h.agent, h.lease, "secret.txt", []byte("topsecret"))
	// 同 User 但无资源白名单：被拒（出示上传者句柄，但令牌不一致先拒）
	_, _ = h.doRaw(t, h.createAgent(t, "mac2:echo"), "GET", "/v1/files/"+pr.FileID+"?lease="+url.QueryEscape(h.lease), nil, http.StatusUnauthorized)
	// 跨 User：被拒
	_, _ = h.doRaw(t, h.user2Token(t), "GET", "/v1/files/"+pr.FileID+"?lease="+url.QueryEscape(h.lease), nil, http.StatusUnauthorized)
	// 无句柄：被拒
	_, _ = h.doRaw(t, h.agent, "GET", "/v1/files/"+pr.FileID, nil, http.StatusUnauthorized)
	// 管理员放行；持有者放行
	_, _ = h.doRaw(t, h.admin, "GET", "/v1/files/"+pr.FileID, nil, http.StatusOK)
	_, _ = h.doRaw(t, h.agent, "GET", "/v1/files/"+pr.FileID+"?lease="+url.QueryEscape(h.lease), nil, http.StatusOK)
}

func TestMultiresourceFileWhitelistNoBypass(t *testing.T) {
	h := fileFixture(t)
	put := putFileOK(t, h.harness, h.agent, h.lease, "secret.txt", []byte("resource-secret"))
	if _, err := h.g.db.Exec(`UPDATE files SET resource = '' WHERE id = ?`, put.FileID); err != nil {
		t.Fatal(err)
	}
	var tokenID string
	if err := h.g.db.QueryRow(`SELECT id FROM tokens WHERE hash = ?`, hashToken(h.agent)).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO token_resources(token_id, device, resource) VALUES (?, ?, ?)`, tokenID, "mac1", "desktop:agent-desktop"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`DELETE FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?`, tokenID, "mac1", "echo"); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		run  func() []byte
	}{
		{
			name: "read",
			run: func() []byte {
				req, err := http.NewRequest(http.MethodGet, h.url+"/v1/files/"+put.FileID+"?lease="+url.QueryEscape(h.lease), nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+h.agent)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				raw, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				return append([]byte(resp.Status+" "), raw...)
			},
		},
		{
			name: "reference",
			run: func() []byte {
				return fileTimedCall(t, h.url, h.agent, h.lease, `{"path":"aru-file:`+put.FileID+`"}`)
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := c.run()
			if !bytes.Contains(raw, []byte(proto.UNAUTHORIZED)) || !bytes.Contains(raw, []byte("file resource is not in token whitelist")) {
				t.Fatalf("want resource-whitelist UNAUTHORIZED, got %s", raw)
			}
		})
	}
}

func TestFilePutMultiResourceRequiresResource(t *testing.T) {
	h := fileFixture(t)
	if _, err := h.g.db.Exec(`INSERT INTO token_resources(token_id, device, resource) SELECT id, ?, ? FROM tokens WHERE hash = ?`, "mac1", "browser:webbridge:work", hashToken(h.agent)); err != nil {
		t.Fatal(err)
	}
	h.do(t, h.agent, "POST", "/v1/leases/release", map[string]string{"lease_id": h.lease}, http.StatusOK)
	waitResourceClean(t, h.harness, "mac1", "echo")
	h.declareResources(t, "mac1", "browser:webbridge:work")
	leaseRaw := acquireBody(t, h.harness, h.agent, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"echo", "browser:webbridge:work"}}, http.StatusOK)
	var lo struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &lo); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		resource string
		status   int
	}{
		{name: "missing resource", status: http.StatusBadRequest},
		{name: "resource outside lease", resource: "desktop:agent-desktop", status: http.StatusBadRequest},
		{name: "resource belongs to lease", resource: "echo", status: http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := url.Values{}
			q.Set("lease", lo.LeaseID)
			q.Set("name", "input.txt")
			if c.resource != "" {
				q.Set("resource", c.resource)
			}
			_, raw := h.doRaw(t, h.agent, "POST", "/v1/files?"+q.Encode(), []byte("data"), c.status)
			if c.status != http.StatusOK && !bytes.Contains(raw, []byte(proto.BAD_REQUEST)) {
				t.Fatalf("want %s, got %s", proto.BAD_REQUEST, raw)
			}
			if c.status == http.StatusOK {
				var file proto.FilePutResponse
				if err := json.Unmarshal(raw, &file); err != nil {
					t.Fatal(err, string(raw))
				}
				stored, err := h.g.getFile(file.FileID)
				if err != nil {
					t.Fatal(err)
				}
				if stored.Resource != c.resource {
					t.Fatalf("stored resource=%q want=%q", stored.Resource, c.resource)
				}
			}
		})
	}
}

func TestFileExpired(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agent := h.createAgent(t, "mac1:echo")
	nodeTok := h.addDevice(t, "mac1")
	startFileNode(t, h, "mac1", nodeTok)
	leaseRaw := acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var lo struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &lo); err != nil {
		t.Fatal(err)
	}
	pr := putFileOK(t, h, agent, lo.LeaseID, "gone.txt", []byte("data"))
	clock.Add(proto.TempFileRetention + time.Hour)
	// 读取被拒
	_, _ = h.doRaw(t, agent, "GET", "/v1/files/"+pr.FileID+"?lease="+url.QueryEscape(lo.LeaseID), nil, http.StatusNotFound)
	// 引用预检拒绝，调用不下发
	raw := fileTimedCall(t, h.url, agent, lo.LeaseID, `{"path":"aru-file:`+pr.FileID+`"}`)
	if !bytes.Contains(raw, []byte(proto.NOT_FOUND)) {
		t.Fatalf("expired ref: want NOT_FOUND, got %s", raw)
	}
}

func TestFilePutStorageFull(t *testing.T) {
	h := fileFixture(t)
	h.g.storageLimit = 8
	raw := putFileExpect(t, h.harness, h.agent, h.lease, "big.bin", "0123456789abcdef", 507)
	if !bytes.Contains(raw, []byte(proto.STORAGE_FULL)) {
		t.Fatalf("want STORAGE_FULL, got %s", raw)
	}
}

func TestStorageFullLateRecheckRemovesContent(t *testing.T) {
	h := fileFixture(t)
	// 预检通过后、复查前把限额调小：复查拒绝且内容文件已删除
	h.g.storageLimit = 5
	putFileExpect(t, h.harness, h.agent, h.lease, "a.txt", "0123456789", 507)
	var count int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM files`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("files rows=%d want=0", count)
	}
}

func TestCheckFileRefsViaCall(t *testing.T) {
	h := fileFixture(t)
	pr := putFileOK(t, h.harness, h.agent, h.lease, "in.txt", []byte("payload"))
	cases := []struct {
		name   string
		params string
		want   string
	}{
		{"literal path", `{"path":"/tmp/in.txt"}`, proto.INVALID_FILE_REF},
		{"literal path array", `{"path":["/tmp/in.txt"]}`, proto.INVALID_FILE_REF},
		{"empty array", `{"path":[]}`, proto.INVALID_FILE_REF},
		{"non-string array element", `{"path":["aru-file:` + pr.FileID + `",3]}`, proto.INVALID_FILE_REF},
		{"wrong prefix", `{"path":"file:abc"}`, proto.INVALID_FILE_REF},
		{"unknown id", `{"path":"aru-file:f_deadbeefdeadbeefdeadbeefdeadbeef"}`, proto.NOT_FOUND},
		{"output filled", `{"path":"aru-file:` + pr.FileID + `","out_path":"/tmp/o"}`, proto.INVALID_FILE_REF},
	}
	for _, c := range cases {
		raw := fileTimedCall(t, h.url, h.agent, h.lease, c.params)
		if !bytes.Contains(raw, []byte(c.want)) {
			t.Fatalf("%s: want %s, got %s", c.name, c.want, raw)
		}
	}
	// 合法引用走通真实节点
	ok := fileTimedCall(t, h.url, h.agent, h.lease, `{"path":"aru-file:`+pr.FileID+`","out_path":""}`)
	if !bytes.Contains(ok, []byte(proto.CallSucceeded)) {
		t.Fatalf("valid scalar ref should succeed, got %s", ok)
	}
	// 释放后同 User 的 u2 拿到新租约，引用 u1 的文件仍被拒（文件归属 User）
	h.do(t, h.agent, "POST", "/v1/leases/release", map[string]string{"lease_id": h.lease}, http.StatusOK)
	waitResourceClean(t, h.harness, "mac1", "echo")
	u2 := h.user2Token(t)
	lease2Raw := acquireBody(t, h.harness, u2, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var l2 struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(lease2Raw, &l2); err != nil {
		t.Fatal(err)
	}
	raw := fileTimedCall(t, h.url, u2, l2.LeaseID, `{"path":"aru-file:`+pr.FileID+`","out_path":""}`)
	if !bytes.Contains(raw, []byte(proto.UNAUTHORIZED)) {
		t.Fatalf("cross user ref: want UNAUTHORIZED, got %s", raw)
	}
}

func TestEvidenceFileRefsCollectArrayReferences(t *testing.T) {
	if got := strings.Join(fileRefsInParams(proto.FileFieldDecl{Input: []string{"files"}}, `{"files":["aru-file:f_one","aru-file:f_two"]}`), ","); got != "f_one,f_two" {
		t.Fatalf("evidence file refs=%s", got)
	}
	h := startGateway(t)
	h.bindResourceAdapter(t, "mac1", "echo", "echo")
	audited, err := h.g.auditParams("mac1", "echo", "echo", json.RawMessage(`{"path":"aru-file:f_one","message":"secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fileRefsInParams(proto.FileFieldDecl{Input: []string{"path"}}, audited), ","); got != "f_one" {
		t.Fatalf("echo path file refs after audit=%s audited=%s", got, audited)
	}
}

func TestNodeArtifactRoundTrip(t *testing.T) {
	h := fileFixture(t)
	seedUploadCall(t, h.harness, h.leaseID, "echo", "c_art", "d_art")
	q := url.Values{}
	q.Set("dispatch_id", "d_art")
	q.Set("name", "out.png")
	_, raw := h.doRaw(t, h.node, "POST", "/v1/node/files?"+q.Encode(), []byte("artifact-bytes"), http.StatusOK)
	var pr proto.FilePutResponse
	if err := json.Unmarshal(raw, &pr); err != nil {
		t.Fatal(err, string(raw))
	}
	// 产物归属租约所属 User：持有者可读
	_, got := h.doRaw(t, h.agent, "GET", "/v1/files/"+pr.FileID+"?lease="+url.QueryEscape(h.lease), nil, http.StatusOK)
	if !bytes.Equal(got, []byte("artifact-bytes")) {
		t.Fatalf("artifact content=%q", got)
	}
	// 跨 User 被拒
	_, _ = h.doRaw(t, h.user2Token(t), "GET", "/v1/files/"+pr.FileID+"?lease="+url.QueryEscape(h.lease), nil, http.StatusUnauthorized)
	// 跨设备节点回传被拒
	node2 := h.addDevice(t, "mac2")
	_, _ = h.doRaw(t, node2, "POST", "/v1/node/files?"+q.Encode(), []byte("x"), http.StatusNotFound)
	// 非法产物名被拒
	bad := url.Values{}
	bad.Set("dispatch_id", "d_art")
	bad.Set("name", "../escape")
	_, br := h.doRaw(t, h.node, "POST", "/v1/node/files?"+bad.Encode(), []byte("x"), http.StatusBadRequest)
	if !bytes.Contains(br, []byte(proto.INVALID_FILE_NAME)) {
		t.Fatalf("want INVALID_FILE_NAME, got %s", br)
	}
}

func TestNodeFileGetRejectsCrossDevice(t *testing.T) {
	h := fileFixture(t)
	token := h.createAgent(t, "mac1:echo", "mac2:echo")
	node2 := h.addDevice(t, "mac2")
	startFileNode(t, h.harness, "mac2", node2)
	leaseRaw := acquireBody(t, h.harness, token, map[string]any{"holder": "t", "device": "mac2", "resource": "echo"}, http.StatusOK)
	var lo struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &lo); err != nil {
		t.Fatal(err)
	}
	content := []byte("device-b-secret-bytes")
	put := putFileOK(t, h.harness, token, lo.LeaseID, "secret.txt", content)

	_, got := h.doRaw(t, h.node, "GET", "/v1/node/files/"+put.FileID, nil, http.StatusUnauthorized)
	if bytes.Contains(got, content) {
		t.Fatalf("cross-device node response exposed file bytes: %q", got)
	}
	_, active := h.doRaw(t, node2, "GET", "/v1/node/files/"+put.FileID, nil, http.StatusOK)
	if !bytes.Equal(active, content) {
		t.Fatalf("active owning node got=%q want=%q", active, content)
	}
	h.do(t, token, "POST", "/v1/leases/release", map[string]string{"lease_id": lo.LeaseID}, http.StatusOK)
	_, _ = h.doRaw(t, node2, "GET", "/v1/node/files/"+put.FileID, nil, http.StatusUnauthorized)
}

func TestLargeResultRoundTrip(t *testing.T) {
	h := fileFixture(t)
	var tid string
	if err := h.g.db.QueryRow(`SELECT id FROM tokens WHERE hash = ?`, hashToken(h.agent)).Scan(&tid); err != nil {
		t.Fatal(err)
	}
	fingerprint := callFingerprint(h.g.auditSecretKey(), h.leaseID, "echo", "echo", []byte(`{}`))
	if err := h.g.insertCall(callRow{
		TokenID: tid, CallID: "c_big", DispatchID: "d_big", ParamsHash: fingerprint,
		LeaseID: h.leaseID, Device: "mac1", Resource: "echo", Tool: "echo",
		Params: `{}`, Status: proto.CallRunning,
	}); err != nil {
		t.Fatal(err)
	}
	// 结果本体是合法 JSON：超限结果落文件存储，读取时展开
	big := append([]byte(`{"data":"`), append(bytes.Repeat([]byte("R"), 128<<10), []byte(`"}`)...)...)
	q := url.Values{}
	q.Set("dispatch_id", "d_big")
	_, raw := h.doRaw(t, h.node, "POST", "/v1/node/results?"+q.Encode(), big, http.StatusOK)
	var pr proto.FilePutResponse
	if err := json.Unmarshal(raw, &pr); err != nil {
		t.Fatal(err, string(raw))
	}
	// 结果存进文件存储：行在、内容一致
	if _, err := h.g.getFile(pr.FileID); err != nil {
		t.Fatal(err)
	}
	persistResultFileFixture(t, h.harness, "d_big", pr.FileID)
	// 幂等重查时展开为原始字节
	b, _ := json.Marshal(map[string]any{
		"call_id": "c_big", "lease_id": h.lease, "resource": "echo", "tool": "echo",
		"params": json.RawMessage(`{}`),
	})
	req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/calls", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+h.agent)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	repRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out struct {
		CallID string          `json:"call_id"`
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(repRaw, &out); err != nil {
		t.Fatalf("unmarshal: %v status=%d raw=%q", err, resp.StatusCode, string(repRaw))
	}
	if !bytes.Equal(bytes.TrimSpace(out.Result), big) {
		t.Fatalf("expanded result len=%d want=%d prefix=%q", len(out.Result), len(big), out.Result[:32])
	}
}

func TestCleanupExpiredFiles(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agent := h.createAgent(t, "mac1:echo")
	nodeTok := h.addDevice(t, "mac1")
	startFileNode(t, h, "mac1", nodeTok)
	leaseRaw := acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var lo struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &lo); err != nil {
		t.Fatal(err)
	}
	young := putFileOK(t, h, agent, lo.LeaseID, "young.txt", []byte("keep"))
	seedUploadCall(t, h, leaseRawID(lo.LeaseID), "echo", "c_art", "d_art")
	nq := url.Values{}
	nq.Set("dispatch_id", "d_art")
	nq.Set("name", "art.bin")
	_, araw := h.doRaw(t, nodeTok, "POST", "/v1/node/files?"+nq.Encode(), []byte("artifact"), http.StatusOK)
	var apr proto.FilePutResponse
	if err := json.Unmarshal(araw, &apr); err != nil {
		t.Fatal(err)
	}

	clock.Add(proto.TempFileRetention + time.Hour)
	n, err := h.g.cleanupExpiredFiles(clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("removed=%d want=1", n)
	}
	_, _ = h.doRaw(t, agent, "GET", "/v1/files/"+young.FileID+"?lease="+url.QueryEscape(lo.LeaseID), nil, http.StatusNotFound)
	_, _ = h.doRaw(t, agent, "GET", "/v1/files/"+apr.FileID+"?lease="+url.QueryEscape(lo.LeaseID), nil, http.StatusOK)

	clock.Add(proto.ArtifactRetention)
	n, err = h.g.cleanupExpiredFiles(clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("artifact removed=%d want=1", n)
	}
	_, _ = h.doRaw(t, agent, "GET", "/v1/files/"+apr.FileID+"?lease="+url.QueryEscape(lo.LeaseID), nil, http.StatusNotFound)
}

func TestExpiredFilesCountUntilCleanup(t *testing.T) {
	old := heartbeatInterval
	heartbeatInterval = time.Hour
	t.Cleanup(func() { heartbeatInterval = old })

	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agent := h.createAgent(t, "mac1:echo")
	nodeTok := h.addDevice(t, "mac1")
	startFileNode(t, h, "mac1", nodeTok)
	leaseID := acquireEcho(t, h, agent)
	body := []byte("12345678")
	put := putFileOK(t, h, agent, leaseID, "quota.bin", body)
	used, err := h.g.storageUsed()
	if err != nil {
		t.Fatal(err)
	}
	if used != int64(len(body)) {
		t.Fatalf("storageUsed=%d want=%d", used, len(body))
	}
	if _, err := h.g.db.Exec(`UPDATE files SET expire_at = ? WHERE id = ?`, clock.Now().Unix()-1, put.FileID); err != nil {
		t.Fatal(err)
	}
	used, err = h.g.storageUsed()
	if err != nil {
		t.Fatal(err)
	}
	if used != int64(len(body)) {
		t.Fatalf("storageUsed=%d want expired disk bytes=%d", used, len(body))
	}
	h.g.storageLimit = int64(len(body))
	q := url.Values{}
	q.Set("lease", leaseID)
	q.Set("name", "next.bin")
	h.doRaw(t, agent, "POST", "/v1/files?"+q.Encode(), body, http.StatusInsufficientStorage)
	if _, err := h.g.cleanupExpiredFiles(clock.Now()); err != nil {
		t.Fatal(err)
	}
	putFileOK(t, h, agent, leaseID, "next.bin", body)
}

// TestFileGetMissingDiskContentDoesNotLeakHostPath 锁定 B5：
// 数据库行存在但磁盘文件缺失或不可读时，GET /v1/files/{id} 与 GET /v1/node/files/{id}
// 返回稳定领域错误（NOT_FOUND / INTERNAL），响应体不得泄露宿主绝对路径。
func TestFileGetMissingDiskContentDoesNotLeakHostPath(t *testing.T) {
	h := fileFixture(t)
	put := putFileOK(t, h.harness, h.agent, h.lease, "gone.txt", []byte("payload"))
	diskPath := filepath.Join(h.g.filesDir(), put.FileID)
	if err := os.Remove(diskPath); err != nil {
		t.Fatal(err)
	}

	assertSafeErr := func(method, path, token string, wantStatus int, wantCode string) {
		t.Helper()
		_, raw := h.doRaw(t, token, method, path, nil, wantStatus)
		if code := errCode(t, raw); code != wantCode {
			t.Fatalf("%s %s code=%s want=%s body=%s", method, path, code, wantCode, raw)
		}
		if bytes.Contains(raw, []byte(h.dir)) {
			t.Fatalf("%s %s leaked host dir %q in response: %s", method, path, h.dir, raw)
		}
	}

	agentPath := "/v1/files/" + put.FileID + "?lease=" + url.QueryEscape(h.lease)
	nodePath := "/v1/node/files/" + put.FileID
	assertSafeErr("GET", agentPath, h.agent, http.StatusNotFound, proto.NOT_FOUND)
	assertSafeErr("GET", nodePath, h.node, http.StatusNotFound, proto.NOT_FOUND)

	// 磁盘路径被替换成目录（不可读）时返回 500 INTERNAL 且同样不泄露宿主绝对路径。
	if err := os.Mkdir(diskPath, 0o700); err != nil {
		t.Fatal(err)
	}
	assertSafeErr("GET", agentPath, h.agent, http.StatusInternalServerError, proto.INTERNAL)
	assertSafeErr("GET", nodePath, h.node, http.StatusInternalServerError, proto.INTERNAL)
}
