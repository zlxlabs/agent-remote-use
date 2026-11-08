package client

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func evidenceTarBytes(t *testing.T, rec any, members map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, body []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(body)), Mode: 0o600}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	add("evidence.json", b)
	for name, body := range members {
		add(name, body)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestEvidenceUnpackChecksManifest(t *testing.T) {
	content := []byte("hello-evidence")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	rec := map[string]any{"files": []map[string]any{{"file_id": "f_1", "name": "a.txt", "sha256": sha, "size": len(content)}}}
	op := mustOp(t, "evidence")
	for _, tc := range []struct {
		name, want string
		body       []byte
	}{
		{"ok", "", evidenceTarBytes(t, rec, map[string][]byte{"files/f_1/a.txt": content})},
		{"missing member", proto.EVIDENCE_INCOMPLETE, evidenceTarBytes(t, rec, nil)},
		{"hash mismatch", proto.FILE_HASH_MISMATCH, evidenceTarBytes(t, rec, map[string][]byte{"files/f_1/a.txt": []byte("HELLO-EVIDENCE")})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			outDir := t.TempDir()
			err := op.Run(&Env{Gateway: srv.URL, Token: "t", Stdout: io.Discard, Stderr: io.Discard}, map[string]string{"lease": "L1", "out": outDir})
			if tc.want == "" {
				got, readErr := os.ReadFile(filepath.Join(outDir, "files", "f_1", "a.txt"))
				if err != nil || readErr != nil || !bytes.Equal(got, content) {
					t.Fatalf("err=%v unpacked=%q read=%v", err, got, readErr)
				}
				return
			}
			if err == nil || !proto.Is(err, tc.want) {
				t.Fatalf("err=%v want %s", err, tc.want)
			}
		})
	}
}
