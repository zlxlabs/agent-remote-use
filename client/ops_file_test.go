package client

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestFileGetVerifiesHashAndSize(t *testing.T) {
	payload := []byte("same-length-payload")
	sum := sha256.Sum256(payload)
	sha := hex.EncodeToString(sum[:])
	size := strconv.Itoa(len(payload))
	op := mustOp(t, "file.get")
	for _, tc := range []struct {
		name, sha, size, want string
		body                  []byte
	}{
		{"ok", sha, size, "", payload},
		{"hash mismatch", sha, size, proto.FILE_HASH_MISMATCH, []byte("SAME-LENGTH-PAYLOAD")},
		{"size mismatch", sha, "1", proto.FILE_HASH_MISMATCH, payload},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-ARU-SHA256", tc.sha)
			w.Header().Set("X-ARU-Size", tc.size)
			_, _ = w.Write(tc.body)
		}))
		out := filepath.Join(t.TempDir(), "out.bin")
		err := op.Run(&Env{Gateway: srv.URL, Token: "t", Stdout: io.Discard}, map[string]string{"id": "f_1", "out": out})
		srv.Close()
		if tc.want == "" {
			got, e := os.ReadFile(out)
			if err != nil || e != nil || !bytes.Equal(got, payload) {
				t.Fatalf("%s err=%v got=%q", tc.name, err, got)
			}
			continue
		}
		if err == nil || !proto.Is(err, tc.want) {
			t.Fatalf("%s err=%v want %s", tc.name, err, tc.want)
		}
		if _, e := os.Stat(out); !os.IsNotExist(e) {
			t.Fatalf("%s left --out", tc.name)
		}
	}
}
