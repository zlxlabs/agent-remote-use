package gateway

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestEvidenceExportFailsWhenArtifactMissing(t *testing.T) {
	h := fileFixture(t)
	content := []byte("evidence-bytes")
	put := putFileOK(t, h.harness, h.agent, h.lease, "note.txt", content)
	_, raw := h.doRaw(t, h.agent, "GET", "/v1/leases/"+h.lease+"/evidence", nil, http.StatusOK)
	members := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		members[hdr.Name] = b
	}
	var rec struct {
		Files []struct {
			FileID string `json:"file_id"`
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(members["evidence.json"], &rec); err != nil {
		t.Fatal(err)
	}
	got := members["files/"+put.FileID+"/"+put.Name]
	sum := sha256.Sum256(got)
	if len(rec.Files) != 1 || rec.Files[0].FileID != put.FileID || rec.Files[0].SHA256 != put.SHA256 || !bytes.Equal(got, content) || hex.EncodeToString(sum[:]) != rec.Files[0].SHA256 {
		t.Fatalf("tar/manifest mismatch files=%+v put=%+v", rec.Files, put)
	}
	if err := os.Remove(filepath.Join(h.dir, "files", put.FileID)); err != nil {
		t.Fatal(err)
	}
	_, raw = h.doRaw(t, h.agent, "GET", "/v1/leases/"+h.lease+"/evidence", nil, http.StatusBadRequest)
	if !bytes.Contains(raw, []byte(proto.EVIDENCE_INCOMPLETE)) {
		t.Fatalf("missing artifact want EVIDENCE_INCOMPLETE, got %s", raw)
	}
}
