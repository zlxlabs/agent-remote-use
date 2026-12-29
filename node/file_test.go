package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type artifactReq struct {
	name          string
	body          []byte
	contentLength int64
}

// fakeGateway 模拟网关的文件端点：可控的分块发送、故障注入与请求记录。
type fakeGateway struct {
	mu sync.Mutex

	fileContent     []byte
	fileName        string
	fileSHA         string
	fileFail        int // 非 0 时文件下载返回该状态码
	chunkSize       int
	chunkDelay      time.Duration
	fetchStarted    chan struct{} // 第一块写出后 close
	holdChunks      chan struct{} // 非 nil 时第二块前阻塞，close 放行
	fetches         int
	artifacts       []artifactReq
	artifactStatus  int           // 非 0 时产物上传返回该状态码
	artifactHold    chan struct{} // 非 nil 时读 body 前阻塞，close 放行
	artifactStarted chan struct{} // 上传请求到达后 close
	results         [][]byte
	resultStatus    int  // 非 0 时结果上传返回该状态码
	executable      bool // true 时 serveFile 发 X-ARU-Executable: 1
	srv             *httptest.Server
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	s := &fakeGateway{chunkSize: 8}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/node/files/", s.serveFile)
	mux.HandleFunc("POST /v1/node/files", s.receiveArtifact)
	mux.HandleFunc("POST /v1/node/results", s.receiveResult)
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *fakeGateway) setFile(content []byte, name string) {
	sum := sha256Hex(content)
	s.mu.Lock()
	s.fileContent, s.fileName, s.fileSHA = content, name, sum
	s.mu.Unlock()
}

func (s *fakeGateway) serveFile(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.fetches++
	fail, content, name, sha := s.fileFail, s.fileContent, s.fileName, s.fileSHA
	started, hold, chunk, delay := s.fetchStarted, s.holdChunks, s.chunkSize, s.chunkDelay
	s.mu.Unlock()
	if fail != 0 {
		w.WriteHeader(fail)
		_, _ = w.Write([]byte(`{"error":"NOT_FOUND","message":"file expired"}`))
		return
	}
	w.Header().Set("X-ARU-File-Name", url.QueryEscape(name))
	w.Header().Set("X-ARU-SHA256", sha)
	w.Header().Set("X-ARU-Size", fmt.Sprint(len(content)))
	if s.executable {
		w.Header().Set("X-ARU-Executable", "1")
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(content)))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for len(content) > 0 {
		n := chunk
		if n > len(content) {
			n = len(content)
		}
		if _, err := w.Write(content[:n]); err != nil {
			return
		}
		content = content[n:]
		if flusher != nil {
			flusher.Flush()
		}
		if started != nil {
			close(started)
			started = nil
		}
		if hold != nil && len(content) > 0 {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
			hold = nil
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		if r.Context().Err() != nil {
			return
		}
	}
}

func (s *fakeGateway) receiveArtifact(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	hold, started := s.artifactHold, s.artifactStarted
	s.artifactStarted = nil
	s.mu.Unlock()
	if started != nil {
		close(started)
	}
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.artifacts = append(s.artifacts, artifactReq{name: r.URL.Query().Get("name"), body: body, contentLength: r.ContentLength})
	status := s.artifactStatus
	artifactID := len(s.artifacts)
	s.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"STORAGE_FULL","message":"storage limit exceeded"}`))
		return
	}
	_, _ = w.Write([]byte(fmt.Sprintf(`{"file_id":"f_art_%d","name":%q,"sha256":%q,"size":%d}`, artifactID, r.URL.Query().Get("name"), sha256Hex(body), len(body))))
}

func (s *fakeGateway) receiveResult(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.results = append(s.results, body)
	status := s.resultStatus
	resultID := len(s.results)
	s.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"STORAGE_FULL"}`))
		return
	}
	_, _ = w.Write([]byte(fmt.Sprintf(`{"file_id":"f_res_%d","sha256":%q,"size":%d}`, resultID, sha256Hex(body), len(body))))
}

func (s *fakeGateway) fetchCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetches
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func errorCodeMatches(got, code string) bool {
	return got == code || strings.HasPrefix(got, code+":")
}

// newNodeForTest 起一个带 echo 适配器、指向假网关的节点。
func newNodeForTest(t *testing.T, gwURL string, ad *echo.Adapter) *Node {
	t.Helper()
	if ad == nil {
		ad = &echo.Adapter{}
	}
	n, err := New(Config{
		GatewayURL: gwURL,
		Token:      "node-token",
		Device:     "mac1",
		DataDir:    t.TempDir(),
		Adapters:   map[string]Invoker{"echo": ad},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.fetchBuf = 8 // 测试用小分块
	return n
}

func grantLease(n *Node, leaseID string) {
	n.mu.Lock()
	n.leases[leaseID] = &leaseEntry{wire: proto.LeaseWire{ID: leaseID, Device: "mac1", Resources: []string{"echo"}}}
	n.mu.Unlock()
}

func releaseLease(n *Node, leaseID string) {
	n.applyLease(proto.WSMessage{Type: "lease_update", Op: "release", Lease: &proto.LeaseWire{ID: leaseID, Device: "mac1", Seq: 1}})
}

func callMsg(callID, leaseID, params string) proto.WSMessage {
	return proto.WSMessage{
		Type: "call", CallID: callID, DispatchID: "d_" + callID,
		LeaseID: leaseID, Device: "mac1", Resource: "echo", Tool: "echo",
		Params: json.RawMessage(params),
	}
}

func TestPrepareReplacesPlaceholderAndReturnsArtifact(t *testing.T) {
	fg := newFakeGateway(t)
	content := []byte("FILE-CONTENT-1234")
	fg.setFile(content, "app.bin")
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")

	resp := n.handleCall(callMsg("c_1", "L1", `{"path":"aru-file:f_test","out_path":""}`))
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("status=%s error=%s result=%s", resp.Status, resp.Error, resp.Result)
	}
	// 跨边界断言：上游实际收到的 params（invocation 记录）里 path 已换成绝对路径
	if ad.Invokes.Load() != 1 {
		t.Fatalf("invokes=%d", ad.Invokes.Load())
	}
	var sent struct {
		Path    string `json:"path"`
		OutPath string `json:"out_path"`
	}
	if err := json.Unmarshal(ad.LastParams, &sent); err != nil {
		t.Fatal(err, string(ad.LastParams))
	}
	if !filepath.IsAbs(sent.Path) || !strings.Contains(sent.Path, filepath.Join("leases", "L1", "files", "f_test", "app.bin")) {
		t.Fatalf("input path=%s", sent.Path)
	}
	if !filepath.IsAbs(sent.OutPath) || !strings.Contains(sent.OutPath, filepath.Join("leases", "L1", "out", "d_c_1", "out_path")) {
		t.Fatalf("out path=%s", sent.OutPath)
	}
	// 文件确实落在租约目录且内容一致
	got, err := os.ReadFile(sent.Path)
	if err != nil || string(got) != string(content) {
		t.Fatalf("fetched file=%q err=%v", got, err)
	}
	// 产物回传：内容与输入一致，结果里 out_path 换成文件 ID
	fg.mu.Lock()
	arts := append([]artifactReq(nil), fg.artifacts...)
	fg.mu.Unlock()
	if len(arts) != 1 || string(arts[0].body) != string(content) || arts[0].name != "out_path" {
		t.Fatalf("artifacts=%+v", arts)
	}
	var result struct {
		OutPath string `json:"out_path"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err, string(resp.Result))
	}
	if result.OutPath != "f_art_1" {
		t.Fatalf("result out_path=%s", result.OutPath)
	}
}

func TestPrepareReplacesFileRefArrayAndKeepsArrayShape(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("FILE-CONTENT-1234"), "app.bin")
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_array", "L1", `{"path":["aru-file:f_one","aru-file:f_two"]}`))
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	var sent struct {
		Path []string `json:"path"`
	}
	if err := json.Unmarshal(ad.LastParams, &sent); err != nil || len(sent.Path) != 2 {
		t.Fatalf("upstream paths=%q error=%v", sent.Path, err)
	}
	for i, id := range []string{"f_one", "f_two"} {
		if !filepath.IsAbs(sent.Path[i]) || !strings.Contains(sent.Path[i], filepath.Join("leases", "L1", "files", id, "app.bin")) {
			t.Fatalf("upstream path[%d]=%q", i, sent.Path[i])
		}
	}
}

func TestCachedFileHashMismatchRedownloads(t *testing.T) {
	fg := newFakeGateway(t)
	content := []byte("AUTHENTIC-CONTENT-12345678")
	fg.setFile(content, "app.bin")
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")

	path := filepath.Join(n.leaseDir("L1"), "files", "f_test", "app.bin")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	corrupted := []byte("TAMPERED-CONTENT-123456789")
	if len(corrupted) != len(content) {
		t.Fatalf("test fixture sizes differ: corrupted=%d authentic=%d", len(corrupted), len(content))
	}
	if err := os.WriteFile(path, corrupted, 0o600); err != nil {
		t.Fatal(err)
	}

	resp := n.handleCall(callMsg("c_cached_hash", "L1", `{"path":"aru-file:f_test","out_path":""}`))
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("status=%s error=%s result=%s", resp.Status, resp.Error, resp.Result)
	}
	fg.mu.Lock()
	artifacts := append([]artifactReq(nil), fg.artifacts...)
	fg.mu.Unlock()
	if len(artifacts) != 1 || string(artifacts[0].body) != string(content) {
		t.Fatalf("upstream artifact bytes=%q want=%q", artifacts, content)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("cached path bytes=%q want=%q", got, content)
	}
}

func TestLiteralPathRejected(t *testing.T) {
	fg := newFakeGateway(t)
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	for i, params := range []string{`{"path":"/tmp/app.zip"}`, `{"path":["/tmp/app.zip"]}`, `{"path":[]}`, `{"path":["aru-file:f_test",3]}`} {
		resp := n.handleCall(callMsg(fmt.Sprintf("c_literal_%d", i), "L1", params))
		if resp.Status != proto.CallFailed || !errorCodeMatches(resp.Error, proto.INVALID_FILE_REF) {
			t.Fatalf("params=%s status=%s error=%s", params, resp.Status, resp.Error)
		}
	}
	if ad.Invokes.Load() != 0 || fg.fetchCount() != 0 {
		t.Fatalf("invalid file ref reached upstream or fetch: invokes=%d fetches=%d", ad.Invokes.Load(), fg.fetchCount())
	}
}

func TestOutputFieldAgentFilledRejected(t *testing.T) {
	fg := newFakeGateway(t)
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_3", "L1", `{"path":"aru-file:f_test","out_path":"/tmp/evil"}`))
	if resp.Status != proto.CallFailed || !errorCodeMatches(resp.Error, proto.INVALID_FILE_REF) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if ad.Invokes.Load() != 0 {
		t.Fatalf("agent output path reached upstream: %d", ad.Invokes.Load())
	}
}

func TestHashMismatchNoInvoke(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("AUTHENTIC-CONTENT-12345678"), "app.bin")
	fg.mu.Lock()
	fg.fileSHA = sha256Hex([]byte("TAMPERED-CONTENT-DIFFERENT")) // 哈希不符
	fg.mu.Unlock()
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_4", "L1", `{"path":"aru-file:f_test"}`))
	if resp.Status != proto.CallFailed || !errorCodeMatches(resp.Error, proto.FILE_HASH_MISMATCH) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if ad.Invokes.Load() != 0 {
		t.Fatalf("hash mismatch reached upstream: %d", ad.Invokes.Load())
	}
	// 半截文件已删除
	matches, _ := filepath.Glob(filepath.Join(n.leaseDir("L1"), "files", "f_test", "*"))
	if len(matches) != 0 {
		t.Fatalf("torn file left behind: %v", matches)
	}
}

func TestInvalidFileNameFromGateway(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("CONTENT-12345678"), "../evil")
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_5", "L1", `{"path":"aru-file:f_test"}`))
	if resp.Status != proto.CallFailed || !errorCodeMatches(resp.Error, proto.INVALID_FILE_NAME) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if ad.Invokes.Load() != 0 {
		t.Fatalf("invalid name reached upstream: %d", ad.Invokes.Load())
	}
}

func TestFetchNotFoundNoInvoke(t *testing.T) {
	fg := newFakeGateway(t)
	fg.mu.Lock()
	fg.fileFail = http.StatusNotFound
	fg.mu.Unlock()
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_6", "L1", `{"path":"aru-file:f_test"}`))
	if resp.Status != proto.CallFailed || !errorCodeMatches(resp.Error, proto.NOT_FOUND) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if ad.Invokes.Load() != 0 {
		t.Fatalf("expired file reached upstream: %d", ad.Invokes.Load())
	}
}

// TestFetchCancelOnRelease 覆盖反例 25：调用在下载输入文件时开始回收，
// 上游不被启动，调用返回 LEASE_EXPIRED。
func TestFetchCancelOnRelease(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("0123456789ABCDEF0123456789ABCDEF"), "slow.bin") // 4 chunks
	fg.mu.Lock()
	fg.fetchStarted = make(chan struct{})
	fg.holdChunks = make(chan struct{})
	fg.mu.Unlock()
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")

	done := make(chan proto.WSMessage, 1)
	go func() { done <- n.handleCall(callMsg("c_7", "L1", `{"path":"aru-file:f_test"}`)) }()

	select {
	case <-fg.fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("download never started")
	}
	releaseLease(n, "L1") // 下载进行中回收开始
	fg.mu.Lock()
	hold := fg.holdChunks
	fg.holdChunks = nil
	fg.mu.Unlock()
	close(hold) // 放行剩余数据

	var resp proto.WSMessage
	select {
	case resp = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("call did not finish")
	}
	if resp.Status != proto.CallFailed || !errorCodeMatches(resp.Error, proto.LEASE_EXPIRED) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if ad.Invokes.Load() != 0 {
		t.Fatalf("upstream started during reclaim: %d", ad.Invokes.Load())
	}
}

// TestFetchAbortMidDownload 锁定 chunk 级中止本身：回收开始后拉取立即中止
// （而非等 prepare 末尾复核兑底），下载不会完成。
func TestFetchAbortMidDownload(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("0123456789ABCDEF0123456789ABCDEF"), "slow.bin")
	fg.mu.Lock()
	fg.fetchStarted = make(chan struct{})
	fg.holdChunks = make(chan struct{})
	fg.mu.Unlock()
	n := newNodeForTest(t, fg.srv.URL, nil)
	grantLease(n, "L1")

	env := &callEnv{CallID: "c_abort", LeaseID: "L1", Device: "mac1", Resource: "echo", Tool: "echo", n: n}
	done := make(chan error, 1)
	go func() {
		_, err := n.fetchInputFile(env, "f_test")
		done <- err
	}()

	select {
	case <-fg.fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("download never started")
	}
	releaseLease(n, "L1") // 下载进行中回收开始
	fg.mu.Lock()
	hold := fg.holdChunks
	fg.holdChunks = nil
	fg.mu.Unlock()
	close(hold) // 放行剩余数据

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("fetch completed even though lease was released mid-download")
		}
		if !proto.Is(err, proto.LEASE_EXPIRED) {
			t.Fatalf("err=%v want LEASE_EXPIRED", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fetch did not finish")
	}
	// 半截文件已删除
	matches, _ := filepath.Glob(filepath.Join(n.leaseDir("L1"), "files", "f_test", "*"))
	if len(matches) != 0 {
		t.Fatalf("torn file left behind: %v", matches)
	}
}

func TestFetchTimeout(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte(strings.Repeat("X", 64)), "slow.bin")
	fg.mu.Lock()
	fg.holdChunks = make(chan struct{})
	fg.mu.Unlock()
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	n.fetchTimeout = 100 * time.Millisecond
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_8", "L1", `{"path":"aru-file:f_test"}`))
	if resp.Status != proto.CallFailed || !errorCodeMatches(resp.Error, proto.INTERNAL) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if ad.Invokes.Load() != 0 {
		t.Fatalf("upstream started after timeout: %d", ad.Invokes.Load())
	}
}

func TestCancelingFirstFileCallerPreservesSharedDownload(t *testing.T) {
	content := []byte("file bytes still needed by the second call")
	opened, joined, release := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/node/files/f_shared" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("X-ARU-File-Name", "file.txt")
		w.Header().Set("X-ARU-SHA256", sha256Hex(content))
		w.(http.Flusher).Flush()
		opened <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write(content)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	n := newNodeForTest(t, srv.URL, nil)
	grantLease(n, "L1")
	firstCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	secondCtx, stopSecond := context.WithCancel(context.Background())
	defer stopSecond()
	first := make(chan error, 1)
	go func() {
		_, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1", ctx: firstCtx}, "f_shared")
		first <- err
	}()
	awaitGate(t, opened, "the first real file request")
	type outcome struct {
		path string
		err  error
	}
	second := make(chan outcome, 1)
	go func() {
		ctx := notifyFileWait{Context: secondCtx, waiting: sync.OnceFunc(func() { close(joined) })}
		path, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1", ctx: ctx}, "f_shared")
		second <- outcome{path, err}
	}()
	awaitGate(t, joined, "second call waiting for the shared request")
	cancel()
	if err := awaitGate(t, first, "first call to cancel before HTTP unblocks"); !proto.Is(err, "CANCELED") {
		t.Errorf("first download error = %v, want CANCELED", err)
	}
	unblock()
	res := awaitGate(t, second, "second call's file")
	if res.err != nil {
		t.Fatalf("canceling first call failed the second: %v", res.err)
	}
	if got, err := os.ReadFile(res.path); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("second call file = %q err=%v", got, err)
	}
	select {
	case <-opened:
		t.Error("the second caller must finish on the same HTTP request")
	default:
	}
}

type notifyFileWait struct {
	context.Context
	waiting func()
}

func (c notifyFileWait) Done() <-chan struct{} {
	c.waiting()
	return c.Context.Done()
}

func TestPartialOnArtifactUploadFailure(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("INPUT-CONTENT-12345678"), "app.bin")
	fg.mu.Lock()
	fg.artifactStatus = http.StatusInsufficientStorage
	fg.mu.Unlock()
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_10", "L1", `{"path":"aru-file:f_test","out_path":""}`))
	if resp.Status != proto.PARTIAL {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if resp.Error != "PARTIAL: out_path" {
		t.Fatalf("error=%s", resp.Error)
	}
	// 工具结果保留，未送达字段置 null
	var result struct {
		Tool    string         `json:"tool"`
		OutPath *string        `json:"out_path"`
		Params  map[string]any `json:"params"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err, string(resp.Result))
	}
	if result.Tool != "echo" || result.OutPath != nil || len(result.Params) != 2 {
		t.Fatalf("result=%s", resp.Result)
	}
}

func TestPartialOnLargeResultStorageFull(t *testing.T) {
	fg := newFakeGateway(t)
	fg.mu.Lock()
	fg.resultStatus = http.StatusInsufficientStorage
	fg.mu.Unlock()
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	payload := strings.Repeat("B", 100<<10)
	blob := `{"blob":"` + payload + `"}`
	resp := n.handleCall(callMsg("c_11", "L1", blob))
	// 大结果存储失败不丢结果：≤16MiB 时随 PARTIAL 内联返回并写明结果未保留。
	if resp.Status != proto.PARTIAL {
		t.Fatalf("status=%s result=%s", resp.Status, resp.Error)
	}
	if resp.Error != "PARTIAL: result not retained ("+proto.STORAGE_FULL+"); inline attached" {
		t.Fatalf("error=%s", resp.Error)
	}
	// 内联的是工具结果（echo 包装后的 tool+params），断言 payload 在场。
	if !bytes.Contains(resp.Result, []byte(payload)) || !bytes.Contains(resp.Result, []byte(`"tool":"echo"`)) {
		t.Fatalf("inline result missing payload: len=%d", len(resp.Result))
	}
}

func TestLargeResultUploadedViaHTTP(t *testing.T) {
	fg := newFakeGateway(t)
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	payload := strings.Repeat("B", 100<<10)
	resp := n.handleCall(callMsg("c_12", "L1", `{"blob":"`+payload+`"}`))
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	// WS 消息只带引用
	var ref struct {
		ResultFile string `json:"result_file"`
	}
	if err := json.Unmarshal(resp.Result, &ref); err != nil || ref.ResultFile != "f_res_1" {
		t.Fatalf("result=%s", resp.Result)
	}
	// 大结果字节经 HTTP 到达网关，与工具结果一致
	fg.mu.Lock()
	got := make([][]byte, len(fg.results))
	copy(got, fg.results)
	fg.mu.Unlock()
	if len(got) != 1 || !strings.Contains(string(got[0]), payload) {
		t.Fatalf("uploaded result len=%d", len(got))
	}
}

func TestSmallResultStaysOnWS(t *testing.T) {
	fg := newFakeGateway(t)
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_13", "L1", `{"message":"small"}`))
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("status=%s", resp.Status)
	}
	fg.mu.Lock()
	results := len(fg.results)
	fg.mu.Unlock()
	if results != 0 {
		t.Fatalf("small result went through HTTP: %d", results)
	}
	if !strings.Contains(string(resp.Result), "small") {
		t.Fatalf("result=%s", resp.Result)
	}
}

// 上传时声明 --executable 的输入文件拉到节点后保留执行位（exec 以该路径
// 作 argv[0] 启动）；改坏 fetchInputFile 的 chmod 会红。
func TestFetchInputFileKeepsExecutableBit(t *testing.T) {
	fg := newFakeGateway(t)
	fg.mu.Lock()
	fg.executable = true
	fg.mu.Unlock()
	fg.setFile([]byte("#!/bin/sh\necho hi"), "run.sh")
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	path, err := n.fetchInputFile(&callEnv{LeaseID: "L1", n: n}, "f_x")
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0o100 == 0 {
		t.Fatalf("executable bit lost: mode=%v", fi.Mode())
	}
}

func TestInputFileCacheMismatch(t *testing.T) {
	for _, change := range []string{"unchanged", "deleted", "overwritten", "recreated", "expired"} {
		t.Run(change, func(t *testing.T) {
			fg := newFakeGateway(t)
			original := []byte("original")
			fg.setFile(original, "input")
			ad := &echo.Adapter{}
			n := newNodeForTest(t, fg.srv.URL, ad)
			grantLease(n, "L1")
			params := `{"path":"aru-file:f_test","out_path":""}`
			first := n.handleCall(callMsg("first", "L1", params))
			if first.Status != proto.CallSucceeded {
				t.Fatalf("first: %+v", first)
			}
			path := filepath.Join(n.leaseDir("L1"), "files", "f_test", "input")
			switch change {
			case "deleted":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "recreated":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("modified"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "overwritten", "expired":
				if err := os.WriteFile(path, []byte("modified"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if change == "expired" {
				fg.mu.Lock()
				fg.fileFail = http.StatusNotFound
				fg.mu.Unlock()
			}
			var logs bytes.Buffer
			if change == "overwritten" {
				oldOutput := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(oldOutput)
			}
			var old *os.File
			var err error
			if change == "overwritten" {
				old, err = os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer old.Close()
			}
			second := n.handleCall(callMsg("second", "L1", params))
			if old != nil {
				b, err := io.ReadAll(old)
				if err != nil || string(b) != "modified" {
					t.Fatalf("old open file=%q err=%v", b, err)
				}
				if !strings.Contains(logs.String(), "input-file-cache-mismatch") {
					t.Fatalf("missing mismatch log: %s", logs.String())
				}
			}
			if change == "expired" {
				if second.Status == proto.CallSucceeded || ad.Invokes.Load() != 1 || !strings.Contains(second.Error, "NOT_FOUND") {
					t.Fatalf("expired: %+v invokes=%d", second, ad.Invokes.Load())
				}
				return
			}
			if second.Status != proto.CallSucceeded {
				t.Fatalf("second: %+v", second)
			}
			fg.mu.Lock()
			arts := append([]artifactReq(nil), fg.artifacts...)
			fg.mu.Unlock()
			if len(arts) != 2 || !bytes.Equal(arts[1].body, original) {
				t.Fatalf("artifacts=%+v", arts)
			}
			want := 2
			if change == "unchanged" {
				want = 1
			}
			if got := fg.fetchCount(); got != want {
				t.Fatalf("fetches=%d want=%d", got, want)
			}
		})
	}
	t.Run("download hash failure preserves old file", func(t *testing.T) {
		fg := newFakeGateway(t)
		fg.setFile([]byte("original"), "input")
		n := newNodeForTest(t, fg.srv.URL, nil)
		grantLease(n, "L1")
		env := &callEnv{n: n, LeaseID: "L1"}
		path, err := n.fetchInputFile(env, "f_test")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("modified"), 0o600); err != nil {
			t.Fatal(err)
		}
		fg.mu.Lock()
		fg.fileContent = []byte("corrupted")
		fg.mu.Unlock()
		_, err = n.fetchInputFile(env, "f_test")
		if err == nil || !strings.Contains(err.Error(), proto.FILE_HASH_MISMATCH) {
			t.Fatalf("error=%v", err)
		}
		b, err := os.ReadFile(path)
		if err != nil || string(b) != "modified" {
			t.Fatalf("old data=%q error=%v", b, err)
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil || len(entries) != 1 || entries[0].Name() != "input" {
			t.Fatalf("files=%v error=%v", entries, err)
		}
	})

	t.Run("concurrent missing", func(t *testing.T) {
		fg := newFakeGateway(t)
		fg.setFile([]byte("original content"), "input")
		n := newNodeForTest(t, fg.srv.URL, nil)
		grantLease(n, "L1")
		env := &callEnv{n: n, LeaseID: "L1"}
		path, err := n.fetchInputFile(env, "f_test")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		started, hold := make(chan struct{}), make(chan struct{})
		fg.mu.Lock()
		fg.fetchStarted, fg.holdChunks = started, hold
		fg.mu.Unlock()
		defer func() {
			select {
			case <-hold:
			default:
				close(hold)
			}
		}()
		type result struct {
			path string
			err  error
		}
		results := make(chan result, 2)
		go func() { p, e := n.fetchInputFile(env, "f_test"); results <- result{p, e} }()
		<-started
		go func() { p, e := n.fetchInputFile(env, "f_test"); results <- result{p, e} }()
		deadline := time.After(5 * time.Second)
		for {
			n.fileMu.Lock()
			flight := n.fileInFlight["L1\x00f_test"]
			ready := flight != nil && flight.waiters == 2
			n.fileMu.Unlock()
			if ready {
				break
			}
			select {
			case <-deadline:
				t.Fatal("second caller did not join flight")
			default:
				runtime.Gosched()
			}
		}
		close(hold)
		for i := 0; i < 2; i++ {
			r := <-results
			if r.err != nil {
				t.Fatal(r.err)
			}
			b, e := os.ReadFile(r.path)
			if e != nil || string(b) != "original content" {
				t.Fatalf("data=%q error=%v", b, e)
			}
		}
		if fg.fetchCount() != 2 {
			t.Fatalf("fetches=%d", fg.fetchCount())
		}
	})

}

func TestEmptyArtifactHTTP11(t *testing.T) {
	doRequest := func(serverURL, token, method, path string, payload any, status int) []byte {
		t.Helper()
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.NewReader(encoded)
		}
		request, err := http.NewRequest(method, serverURL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		if payload != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != status {
			t.Fatalf("%s %s status=%d want=%d body=%s", method, path, response.StatusCode, status, data)
		}
		return data
	}
	var length int64
	var encoding []string
	var captureMu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captureMu.Lock()
		length, encoding = r.ContentLength, r.TransferEncoding
		captureMu.Unlock()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		_, _ = fmt.Fprintf(w, `{"file_id":"f_empty","sha256":%q,"size":%d}`, sha256Hex(body), len(body))
	}))
	defer srv.Close()
	n := newNodeForTest(t, srv.URL, nil)
	path := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := n.uploadArtifact(&callEnv{n: n, DispatchID: "d1"}, path)
	if err != nil || id != "f_empty" {
		t.Fatalf("id=%q error=%v", id, err)
	}
	captureMu.Lock()
	defer captureMu.Unlock()
	if length != 0 || len(encoding) != 0 {
		t.Fatalf("ContentLength=%d TransferEncoding=%v", length, encoding)
	}
	// Exercise the actual node and gateway, including the gateway's length guard.
	dir := t.TempDir()
	admin, err := gateway.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	var uploadMu sync.Mutex
	var uploadLength int64 = -2
	var uploadEncoding []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/node/files" && r.URL.Query().Get("name") == "file" {
			uploadMu.Lock()
			uploadLength, uploadEncoding = r.ContentLength, append([]string(nil), r.TransferEncoding...)
			uploadMu.Unlock()
		}
		g.Handler().ServeHTTP(w, r)
	}))
	defer server.Close()
	var device, agent struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(doRequest(server.URL, admin, http.MethodPost, "/v1/admin/devices", map[string]any{"name": "mac1"}, http.StatusOK), &device); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(doRequest(server.URL, admin, http.MethodPost, "/v1/admin/tokens", map[string]any{"kind": proto.KindAgent, "user": "test", "resources": "mac1:fs", "capabilities": "fs"}, http.StatusOK), &agent); err != nil {
		t.Fatal(err)
	}
	unknown, err := http.NewRequest(http.MethodPost, server.URL+"/v1/node/files?dispatch_id=missing&name=unknown", io.NopCloser(strings.NewReader("")))
	if err != nil {
		t.Fatal(err)
	}
	unknown.Header.Set("Authorization", "Bearer "+device.Token)
	unknownResp, err := http.DefaultClient.Do(unknown)
	if err != nil {
		t.Fatal(err)
	}
	unknownResp.Body.Close()
	if unknownResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown length status=%d", unknownResp.StatusCode)
	}
	root := t.TempDir()
	src := filepath.Join(root, "empty")
	if err := os.WriteFile(src, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	connected := make(chan struct{}, 1)
	node, err := New(Config{GatewayURL: server.URL, Token: device.Token, Device: "mac1", DataDir: t.TempDir(), AllowFS: true, FSRoots: []string{root}, Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- node.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node not connected")
	}
	idLease, secret, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	handle := idLease + "." + secret
	doRequest(server.URL, agent.Token, http.MethodPost, "/v1/leases", map[string]any{"holder": "test", "device": "mac1", "resource": "fs", "lease_id": idLease, "holder_key_hash": proto.HashLeaseSecret(secret)}, http.StatusOK)
	raw := doRequest(server.URL, agent.Token, http.MethodPost, "/v1/calls", map[string]any{"call_id": "empty_pull", "lease_id": handle, "resource": "fs", "tool": "pull", "params": map[string]string{"path": src}}, http.StatusOK)
	var result struct {
		Status string            `json:"status"`
		Error  string            `json:"error"`
		Result fsdecl.PullResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != proto.CallSucceeded || result.Result.File == "" || result.Result.Size != 0 || result.Result.SHA256 != sha256Hex(nil) {
		t.Fatalf("pull=%s", raw)
	}
	uploadMu.Lock()
	defer uploadMu.Unlock()
	if uploadLength != 0 || len(uploadEncoding) != 0 {
		t.Fatalf("gateway ContentLength=%d TransferEncoding=%v", uploadLength, uploadEncoding)
	}
	download := doRequest(server.URL, agent.Token, http.MethodGet, "/v1/files/"+url.PathEscape(result.Result.File)+"?lease="+url.QueryEscape(handle), nil, http.StatusOK)
	if len(download) != 0 {
		t.Fatalf("download=%q", download)
	}

}
