package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type quotaGateReader struct {
	started chan struct{}
	release chan struct{}
	data    *bytes.Reader
	once    sync.Once
}

func (r *quotaGateReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		close(r.started)
		<-r.release
	})
	return r.data.Read(p)
}

type quotaCountReader struct {
	reads int
	data  *bytes.Reader
}

func (r *quotaCountReader) Read(p []byte) (int, error) {
	r.reads++
	return r.data.Read(p)
}

type quotaErrorReader struct {
	read bool
}

func (r *quotaErrorReader) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		return copy(p, "xx"), nil
	}
	return 0, errors.New("injected request disconnect")
}

func quotaUploadRequest(t *testing.T, leaseID, name string, body io.Reader, length int64) *http.Request {
	t.Helper()
	q := url.Values{}
	q.Set("lease", leaseID)
	q.Set("name", name)
	r := httptest.NewRequest(http.MethodPost, "/v1/files?"+q.Encode(), body)
	r.ContentLength = length
	return r
}

func TestFileQuotaReservationRejectsConcurrentUploadBeforeRead(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	h.g.storageLimit = 10
	id, err := h.g.lookupToken(h.agent)
	if err != nil {
		t.Fatal(err)
	}
	gate := &quotaGateReader{started: make(chan struct{}), release: make(chan struct{}), data: bytes.NewReader([]byte("123456"))}
	firstResponse := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		handleFilePut(h.g, id, firstResponse, quotaUploadRequest(t, h.lease, "first.bin", gate, 6))
		close(firstDone)
	}()
	select {
	case <-gate.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first upload did not enter body read")
	}

	laterBody := &quotaCountReader{data: bytes.NewReader([]byte("12345"))}
	laterResponse := httptest.NewRecorder()
	handleFilePut(h.g, id, laterResponse, quotaUploadRequest(t, h.lease, "later.bin", laterBody, 5))
	if laterResponse.Code != http.StatusInsufficientStorage || !strings.Contains(laterResponse.Body.String(), proto.STORAGE_FULL) {
		t.Fatalf("later upload status=%d body=%s, want pre-write STORAGE_FULL", laterResponse.Code, laterResponse.Body.String())
	}
	if laterBody.reads != 0 {
		t.Fatalf("rejected upload read body %d times before quota reservation", laterBody.reads)
	}
	close(gate.release)
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("first upload did not complete after release")
	}
	if firstResponse.Code != http.StatusOK {
		t.Fatalf("first upload status=%d body=%s", firstResponse.Code, firstResponse.Body.String())
	}
	if h.g.reservedBytes != 0 || len(h.g.inFlightFiles) != 0 {
		t.Fatalf("reservation leaked: bytes=%d files=%d", h.g.reservedBytes, len(h.g.inFlightFiles))
	}
}

func TestFileQuotaReservationReleasedAfterRequestReadFailure(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	id, err := h.g.lookupToken(h.agent)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handleFilePut(h.g, id, response, quotaUploadRequest(t, h.lease, "broken.bin", &quotaErrorReader{}, 8))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("failed body status=%d body=%s", response.Code, response.Body.String())
	}
	h.g.mu.Lock()
	reserved, flights := h.g.reservedBytes, len(h.g.inFlightFiles)
	h.g.mu.Unlock()
	if reserved != 0 || flights != 0 {
		t.Fatalf("request failure leaked reservation: bytes=%d files=%d", reserved, flights)
	}
	put := putFileOK(t, h.harness, h.agent, h.lease, "next.bin", []byte("legal"))
	if _, err := h.g.getFile(put.FileID); err != nil {
		t.Fatalf("legal upload after release failed: %v", err)
	}
}

func TestNodeResultPutRechecksActualWrittenSize(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	agent, err := h.g.lookupToken(h.agent)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := callFingerprint(h.g.auditSecretKey(), h.leaseID, "echo", "echo", []byte(`{}`))
	if err := h.g.insertCall(callRow{
		TokenID: agent.tokenID, CallID: "c_quota", DispatchID: "d_quota", ParamsHash: fingerprint,
		LeaseID: h.leaseID, Device: "mac1", Resource: "echo", Tool: "echo",
		Params: `{}`, Status: proto.CallRunning,
	}); err != nil {
		t.Fatal(err)
	}
	h.g.storageLimit = 8
	nodeID, err := h.g.lookupToken(h.node)
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{}
	q.Set("dispatch_id", "d_quota")
	r := httptest.NewRequest(http.MethodPost, "/v1/node/results?"+q.Encode(), strings.NewReader("more-than-eight"))
	r.ContentLength = 1
	response := httptest.NewRecorder()
	handleNodeResultPut(h.g, nodeID, response, r)
	if response.Code != http.StatusInsufficientStorage || !strings.Contains(response.Body.String(), proto.STORAGE_FULL) {
		t.Fatalf("oversized result status=%d body=%s", response.Code, response.Body.String())
	}
	var files int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM files`).Scan(&files); err != nil {
		t.Fatal(err)
	}
	used, err := h.g.storageUsed()
	if err != nil {
		t.Fatal(err)
	}
	if files != 0 || used != 0 || h.g.reservedBytes != 0 {
		t.Fatalf("rejected result left state: rows=%d used=%d reserved=%d", files, used, h.g.reservedBytes)
	}
}

func TestCleanupOrphanFilesAndPreservesInFlightFiles(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	if err := os.MkdirAll(h.g.filesDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(h.g.filesDir(), "orphan")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	flightID := "f_reserved_test"
	h.g.mu.Lock()
	if _, err := h.g.reserveFileLocked(flightID, 5); err != nil {
		h.g.mu.Unlock()
		t.Fatal(err)
	}
	h.g.mu.Unlock()
	flightPath := filepath.Join(h.g.filesDir(), flightID)
	if err := os.WriteFile(flightPath, []byte("write"), 0o600); err != nil {
		t.Fatal(err)
	}
	used, err := h.g.storageUsed()
	if err != nil || used != int64(len("orphan")+len("write")) {
		t.Fatalf("storageUsed=%d err=%v want all actual disk bytes", used, err)
	}
	removed, err := h.g.cleanupExpiredFiles(time.Now())
	if err != nil || removed != 1 {
		t.Fatalf("cleanup removed=%d err=%v want one orphan", removed, err)
	}
	if _, err := os.Stat(flightPath); err != nil {
		t.Fatalf("cleanup removed in-flight file: %v", err)
	}
	h.g.releaseFileReservation(flightID)
	removed, err = h.g.cleanupExpiredFiles(time.Now())
	if err != nil || removed != 1 {
		t.Fatalf("post-flight cleanup removed=%d err=%v want one orphan", removed, err)
	}
	if _, err := os.Stat(flightPath); !os.IsNotExist(err) {
		t.Fatalf("orphan survived after flight release: %v", err)
	}
}

func TestOpenCleansOrphanFilesAtStartup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := Init(dir); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(dir, "files", "crash-orphan")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("left by prior process"), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("startup left orphan file: %v", err)
	}
}

type quotaTrackingReader struct {
	remaining int
	readBytes int
}

func (r *quotaTrackingReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	r.remaining -= n
	r.readBytes += n
	return n, nil
}

func TestFileQuotaRejectsInt64Overflow(t *testing.T) {
	t.Parallel()
	h := fileFixture(t)
	h.g.storageLimit = 64

	// 1) HTTP 入口传 Content-Length = math.MaxInt64（含已有磁盘占用与在途预留叠加）：
	// 在 reserve 阶段立即返回 507 STORAGE_FULL，绝不回绕通过，且不读取请求体。
	putFileOK(t, h.harness, h.agent, h.lease, "seed.bin", []byte("0123456789"))
	h.g.mu.Lock()
	if _, err := h.g.reserveFileLocked("f_other_flight", 5); err != nil {
		h.g.mu.Unlock()
		t.Fatal(err)
	}
	h.g.mu.Unlock()

	overflowBody := &quotaCountReader{data: bytes.NewReader([]byte("overflow"))}
	req := quotaUploadRequest(t, h.lease, "maxint.bin", overflowBody, math.MaxInt64)
	req.Header.Set("Authorization", "Bearer "+h.agent)
	resp := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(resp, req)
	if resp.Code != http.StatusInsufficientStorage || !strings.Contains(resp.Body.String(), proto.STORAGE_FULL) {
		t.Fatalf("MaxInt64 upload status=%d body=%s, want 507 STORAGE_FULL", resp.Code, resp.Body.String())
	}
	if overflowBody.reads != 0 {
		t.Fatalf("MaxInt64 upload read body %d times past reserve", overflowBody.reads)
	}

	// 2) 直接检查 reserveFileLocked / checkReservedFileSizeLocked 边界：
	// size < 0、used > limit、超大预留叠加、actual = math.MaxInt64 均不得溢出通过。
	h.g.mu.Lock()
	if _, err := h.g.reserveFileLocked("f_neg", -1); !proto.Is(err, proto.BAD_REQUEST) {
		h.g.mu.Unlock()
		t.Fatalf("negative size want BAD_REQUEST, got %v", err)
	}
	h.g.reservedBytes = math.MaxInt64 - 2
	if _, err := h.g.reserveFileLocked("f_res_overflow", 10); !proto.Is(err, proto.STORAGE_FULL) {
		h.g.mu.Unlock()
		t.Fatalf("reservedBytes overflow want STORAGE_FULL, got %v", err)
	}
	h.g.releaseFileReservationLocked("f_other_flight")
	h.g.reservedBytes = 0
	if _, err := h.g.reserveFileLocked("f_recheck", 4); err != nil {
		h.g.mu.Unlock()
		t.Fatal(err)
	}
	if err := h.g.checkReservedFileSizeLocked("f_recheck", math.MaxInt64); !proto.Is(err, proto.STORAGE_FULL) {
		h.g.mu.Unlock()
		t.Fatalf("checkReservedFileSizeLocked MaxInt64 want STORAGE_FULL, got %v", err)
	}
	h.g.releaseFileReservationLocked("f_recheck")
	h.g.mu.Unlock()

	// 3) 声明小 Content-Length 但实际正文超过剩余配额：必须在 limit+1 处截断拒收，
	// 既不写满磁盘也不把剩余流耗尽，且不留磁盘文件或数据库行。
	h.g.storageLimit = 20 // seed.bin 已占 10 字节，剩余配额 10 字节
	stream := &quotaTrackingReader{remaining: 4096}
	spoofed := quotaUploadRequest(t, h.lease, "spoofed.bin", stream, 2)
	spoofed.Header.Set("Authorization", "Bearer "+h.agent)
	spoofResp := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(spoofResp, spoofed)
	var failure proto.Error
	if err := json.Unmarshal(spoofResp.Body.Bytes(), &failure); spoofResp.Code != http.StatusInsufficientStorage || err != nil || failure.Code != proto.STORAGE_FULL {
		t.Fatalf("spoofed oversized body status=%d body=%s decode=%v, want 507 STORAGE_FULL", spoofResp.Code, spoofResp.Body.String(), err)
	}
	if stream.readBytes > 11 {
		t.Fatalf("upload body was not truncated at limit+1 (11): read %d bytes", stream.readBytes)
	}
	used, err := h.g.storageUsed()
	if err != nil || used != 10 {
		t.Fatalf("storageUsed=%d err=%v, want only seed.bin (10 bytes)", used, err)
	}
	var rows int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM files`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("files count=%d err=%v, want 1", rows, err)
	}
}
