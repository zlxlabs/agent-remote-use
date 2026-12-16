package client

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
			memberPath := filepath.Join(outDir, "files", "f_1", "a.txt")
			manifestPath := filepath.Join(outDir, "evidence.json")
			oldManifest := []byte("previous evidence manifest")
			oldContent := []byte("previous artifact")
			if tc.name == "missing member" {
				// 旧目录恰巧有与新清单匹配的文件，不得让残缺的新 tar 通过。
				oldContent = content
			}
			if err := os.MkdirAll(filepath.Dir(memberPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.want != "" {
				if err := os.WriteFile(memberPath, oldContent, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(manifestPath, oldManifest, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := op.Run(&Env{Gateway: srv.URL, Token: "t", Stdout: io.Discard, Stderr: io.Discard}, map[string]string{"lease": "L1", "out": outDir})
			if tc.want == "" {
				got, readErr := os.ReadFile(manifestPath)
				if err != nil || readErr != nil || !json.Valid(got) {
					t.Fatalf("err=%v manifest=%q read=%v", err, got, readErr)
				}
			} else {
				if !proto.Is(err, tc.want) {
					t.Errorf("err=%v want %s", err, tc.want)
				}
				got, err := os.ReadFile(manifestPath)
				if err != nil || !bytes.Equal(got, oldManifest) {
					t.Errorf("previous manifest changed: %q (%v)", got, err)
				}
			}
			wantContent := oldContent
			if tc.want == "" {
				wantContent = content
			}
			got, readErr := os.ReadFile(memberPath)
			if readErr != nil || !bytes.Equal(got, wantContent) {
				t.Errorf("artifact=%q read=%v want %q", got, readErr, wantContent)
			}
			entries, err := os.ReadDir(outDir)
			if err != nil || len(entries) != 2 || entries[0].Name() != "evidence.json" || entries[1].Name() != "files" {
				t.Fatalf("unexpected output entries: %v (%v)", entries, err)
			}
		})
	}
}

func TestEvidenceUnpackRejectsExistingMembers(t *testing.T) {
	const artifact = "files/f_1/a.txt"
	content := []byte("new evidence artifact")
	sum := sha256.Sum256(content)
	rec := map[string]any{"files": []map[string]any{{"file_id": "f_1", "name": "a.txt", "sha256": hex.EncodeToString(sum[:]), "size": len(content)}}}
	body := evidenceTarBytes(t, rec, map[string][]byte{artifact: content})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	op := mustOp(t, "evidence")
	for _, tc := range []struct {
		name, conflict string
		mode           os.FileMode
	}{
		{"manifest file", "evidence.json", 0},
		{"artifact file", artifact, 0},
		{"artifact directory", artifact, os.ModeDir},
		{"artifact dangling symlink", artifact, os.ModeSymlink},
		{"parent file", "files/f_1", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			t.Chdir(out)
			target := filepath.FromSlash(tc.conflict)
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				t.Fatal(err)
			}
			var err error
			switch tc.mode {
			case os.ModeDir:
				err = os.Mkdir(target, 0o700)
			case os.ModeSymlink:
				err = os.Symlink("missing.txt", target)
			default:
				err = os.WriteFile(target, []byte("old evidence bytes"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := evidenceOutputSnapshot(t, out)
			err = op.Run(&Env{Gateway: srv.URL, Token: "t", Stdout: io.Discard, Stderr: io.Discard}, map[string]string{"lease": "L1", "out": "."})
			if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), tc.conflict) {
				t.Errorf("err=%v, want BAD_REQUEST identifying %s", err, tc.conflict)
			}
			if after := evidenceOutputSnapshot(t, out); !maps.Equal(after, before) {
				t.Errorf("output changed: before=%q after=%q", before, after)
			}
		})
	}
}

func TestEvidenceUnpackReportsMissingContent(t *testing.T) {
	rec := map[string]any{"files": []map[string]any{{"file_id": "f_missing", "name": "input.txt", "sha256": "digest", "size": 12, "kind": "input", "content_missing": true}}}
	body := evidenceTarBytes(t, rec, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()
	var out bytes.Buffer
	err := mustOp(t, "evidence").Run(&Env{Gateway: srv.URL, Token: "t", Stdout: &out, Stderr: io.Discard}, map[string]string{"lease": "L1", "out": filepath.Join(t.TempDir(), "bundle")})
	if err != nil || !strings.Contains(out.String(), "f_missing") {
		t.Fatalf("output=%s err=%v", out.String(), err)
	}
}

func TestEvidenceUnpackRejectsPresentMarkedMissing(t *testing.T) {
	rec := map[string]any{"files": []map[string]any{{"file_id": "f_missing", "name": "input.txt", "sha256": "invalid", "size": 3, "kind": "input", "content_missing": true}}}
	body := evidenceTarBytes(t, rec, map[string][]byte{"files/f_missing/input.txt": []byte("bad")})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()
	err := mustOp(t, "evidence").Run(&Env{Gateway: srv.URL, Token: "t", Stdout: io.Discard, Stderr: io.Discard}, map[string]string{"lease": "L1", "out": filepath.Join(t.TempDir(), "bundle")})
	if !proto.Is(err, proto.EVIDENCE_INCOMPLETE) {
		t.Fatalf("err=%v want EVIDENCE_INCOMPLETE", err)
	}
}

func TestEvidenceMissingContentRejectsExistingPath(t *testing.T) {
	const member = "files/f_missing/a.txt"
	rec := map[string]any{"files": []map[string]any{{"file_id": "f_missing", "name": "a.txt", "kind": "input", "content_missing": true}}}
	body := evidenceTarBytes(t, rec, nil)
	for _, mode := range []os.FileMode{0, os.ModeDir, os.ModeSymlink} {
		t.Run(mode.String(), func(t *testing.T) {
			out := t.TempDir()
			target := filepath.Join(out, member)
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				t.Fatal(err)
			}
			var err error
			switch mode {
			case os.ModeDir:
				err = os.Mkdir(target, 0700)
			case os.ModeSymlink:
				err = os.Symlink("absent", target)
			default:
				err = os.WriteFile(target, []byte("old"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := evidenceOutputSnapshot(t, out)
			_, _, _, err = unpackEvidence(bytes.NewReader(body), out)
			if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "evidence output member already exists") {
				t.Fatalf("err=%v", err)
			}
			if after := evidenceOutputSnapshot(t, out); !maps.Equal(before, after) {
				t.Fatalf("output changed: before=%v after=%v", before, after)
			}
		})
	}
}

func TestEvidenceMissingContentRequiresInputKind(t *testing.T) {
	for _, kind := range []string{"artifact", "output", "result", "", "input"} {
		t.Run(kind, func(t *testing.T) {
			entry := map[string]any{"file_id": "f_missing", "name": "input.txt", "content_missing": true}
			if kind != "" {
				entry["kind"] = kind
			}
			out := t.TempDir()
			before := evidenceOutputSnapshot(t, out)
			_, _, _, err := unpackEvidence(bytes.NewReader(evidenceTarBytes(t, map[string]any{"files": []any{entry}}, nil)), out)
			if kind == "input" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !proto.Is(err, proto.EVIDENCE_INCOMPLETE) {
				t.Errorf("kind=%q err=%v", kind, err)
			}
			if after := evidenceOutputSnapshot(t, out); !maps.Equal(before, after) {
				t.Errorf("output changed: %v", after)
			}
		})
	}
}

func TestEvidenceMissingContentReservesFileIDDirectory(t *testing.T) {
	rec := map[string]any{"files": []map[string]any{{"file_id": "f_missing", "name": "input.txt", "kind": "input", "content_missing": true}}}
	body := evidenceTarBytes(t, rec, nil)
	for _, kind := range []string{"empty", "file", "symlink", "rollback", "success"} {
		t.Run(kind, func(t *testing.T) {
			out := t.TempDir()
			if kind != "rollback" && kind != "success" {
				if err := os.MkdirAll(filepath.Join(out, "files"), 0700); err != nil {
					t.Fatal(err)
				}
				dir := filepath.Join(out, "files", "f_missing")
				if kind == "symlink" {
					if err := os.Symlink("absent", dir); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Mkdir(dir, 0700); err != nil {
						t.Fatal(err)
					}
					if kind == "file" {
						if err := os.WriteFile(filepath.Join(dir, "input.txt"), []byte("old"), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if kind == "rollback" {
				if err := os.WriteFile(filepath.Join(out, "evidence.json"), []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := evidenceOutputSnapshot(t, out)
			_, _, _, err := unpackEvidence(bytes.NewReader(body), out)
			if kind == "success" {
				if err != nil {
					t.Fatal(err)
				}
				entries, err := os.ReadDir(filepath.Join(out, "files", "f_missing"))
				if err != nil || len(entries) != 0 {
					t.Fatalf("entries=%v err=%v", entries, err)
				}
				return
			}
			if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "evidence output member already exists") {
				t.Errorf("kind=%s err=%v", kind, err)
			}
			if after := evidenceOutputSnapshot(t, out); !maps.Equal(before, after) {
				t.Errorf("output changed before=%v after=%v", before, after)
			}
		})
	}
	t.Run("link failure after publication", func(t *testing.T) {
		out := t.TempDir()
		root, err := os.OpenRoot(out)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		const stage = ".stage"
		if err := root.MkdirAll(stage+"/files/f_live", 0700); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{stage + "/evidence.json", stage + "/files/f_live/a.txt"} {
			if err := root.WriteFile(path, []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		before := evidenceOutputSnapshot(t, out)
		injected := errors.New("link failed")
		err = publishEvidenceReserved(root, stage, []string{"files/f_missing/input.txt"}, func(src, dst string) error {
			if dst == "files/f_live/a.txt" {
				if _, err := root.Stat("evidence.json"); err != nil {
					t.Fatalf("manifest not yet published: %v", err)
				}
				return injected
			}
			return root.Link(src, dst)
		})
		if !errors.Is(err, injected) {
			t.Fatalf("err=%v", err)
		}
		if after := evidenceOutputSnapshot(t, out); !maps.Equal(before, after) {
			t.Fatalf("output changed before=%v after=%v", before, after)
		}
	})
}
