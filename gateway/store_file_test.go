package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// 放在 MultiReader 的最后一段：声明长度与实际长度一致，只有落盘期间
// 文件目录新增的占用会把这次上传推过配额。
type quotaDiskGrowthAtEOF struct{ path string }

func (r quotaDiskGrowthAtEOF) Read([]byte) (int, error) {
	if err := os.WriteFile(r.path, []byte("other"), 0o600); err != nil {
		return 0, err
	}
	return 0, io.EOF
}

func TestFileQuotaRejectsDiskGrowthBeforeCommit(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	l := h.insertLeaseForToken(t, agent, "mac1", "echo")
	h.g.storageLimit = 10
	handle := l.ID + ".handle-secret"
	const body = "upload"
	growth := quotaDiskGrowthAtEOF{path: filepath.Join(h.g.filesDir(), "other-file")}
	req := quotaUploadRequest(t, handle, "rejected.bin", io.MultiReader(strings.NewReader(body), growth), int64(len(body)))
	req.Header.Set("Authorization", "Bearer "+agent)
	resp := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(resp, req)
	var failure proto.Error
	if err := json.Unmarshal(resp.Body.Bytes(), &failure); resp.Code != http.StatusInsufficientStorage || err != nil || failure.Code != proto.STORAGE_FULL {
		t.Fatalf("upload status=%d body=%s decode=%v, want 507 STORAGE_FULL", resp.Code, resp.Body.String(), err)
	}
	files, err := h.g.listFilesByLease(l.ID)
	if err != nil || len(files) != 0 {
		t.Fatalf("rejected upload left %d file rows, err=%v", len(files), err)
	}
	entries, err := os.ReadDir(h.g.filesDir())
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(growth.path) {
		t.Fatalf("got files %v err=%v, want only the unrelated file", entries, err)
	}
	// 剩余的 5 字节应全部可用；被拒上传不能遗留预留量。
	putFileOK(t, h, agent, handle, "fits.bin", []byte("12345"))
}
