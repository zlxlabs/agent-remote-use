package client

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMCPFileGetPreservesSafeFilenameAndExtension(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	content := []byte("workbook payload")
	sum := sha256.Sum256(content)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/files/f_excel" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("X-ARU-File-Name", url.QueryEscape("report.xlsx"))
		w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-ARU-Size", fmt.Sprint(len(content)))
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	}))
	defer srv.Close()
	result, rpcErr := fileGetMCP(&Env{Gateway: srv.URL, Token: "agent"}, "f_excel", "L-1", time.Now().Add(time.Minute))
	if rpcErr != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("file_get rpc=%v result=%+v", rpcErr, result)
	}
	path := result.Content[0].Text
	if filepath.Base(path) != "report.xlsx" || !strings.HasPrefix(filepath.Base(filepath.Dir(path)), "aru-file-") {
		t.Fatalf("returned path=%q must be a temp subdirectory ending in report.xlsx", path)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("saved bytes=%q err=%v", got, err)
	}
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
}

func TestMCPFileGetInvalidNameFallsBackToSafeID(t *testing.T) {
	content := []byte("document")
	sum := sha256.Sum256(content)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-ARU-File-Name", url.QueryEscape("../../escape.pdf"))
		w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-ARU-Size", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	}))
	defer srv.Close()
	result, rpcErr := fileGetMCP(&Env{Gateway: srv.URL, Token: "agent"}, "f_bad/id", "L-1", time.Now().Add(time.Minute))
	if rpcErr != nil || result.IsError {
		t.Fatalf("file_get rpc=%v result=%+v", rpcErr, result)
	}
	path := result.Content[0].Text
	if filepath.Base(path) != "file-f_bad_id" {
		t.Fatalf("unsafe header fallback path=%q", path)
	}
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
}

func TestMCPFileGetTimeoutCancelsAndRemovesPartialFile(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	partial := bytes.Repeat([]byte("x"), mcpInlineImageLimit+1)
	started := make(chan struct{})
	canceled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-ARU-File-Name", "report.xlsx")
		w.Header().Set("X-ARU-SHA256", strings.Repeat("0", 64))
		w.Header().Set("X-ARU-Size", fmt.Sprint(len(partial)+1))
		w.Header().Set("Content-Length", fmt.Sprint(len(partial)+1))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(partial)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer srv.Close()
	result, rpcErr := fileGetMCP(&Env{Gateway: srv.URL, Token: "agent"}, "f_timeout", "L-1", time.Now().Add(150*time.Millisecond))
	if rpcErr != nil || !result.IsError || !strings.Contains(result.Content[0].Text, "MCP_TIMEOUT") {
		t.Fatalf("timeout result rpc=%v result=%+v", rpcErr, result)
	}
	select {
	case <-started:
	default:
		t.Fatal("gateway did not send the partial file body")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway request was not canceled at the MCP deadline")
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("timed out file_get left temporary files: %v", entries)
	}
}

func TestMCPFilePutTimeoutBoundsRequestAndReportsTimeout(t *testing.T) {
	payload := []byte("upload body bounded by MCP deadline")
	path := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	var gotBody []byte
	var gotLength int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upload request: %v", err)
		}
		gotLength = r.ContentLength
		close(requestStarted)
		<-r.Context().Done()
		close(requestCanceled)
	}))
	defer srv.Close()
	now := time.Now
	result, rpcErr := callToolWithClock(&Env{Gateway: srv.URL, Token: "agent"}, mustJSON(t, map[string]any{
		"name":      "file_put",
		"arguments": map[string]any{"path": path, "lease": "L-1"},
	}), nil, 150*time.Millisecond, now)
	if rpcErr != nil || !result.IsError || !strings.Contains(result.Content[0].Text, "MCP_TIMEOUT") {
		t.Fatalf("file_put timeout rpc=%v result=%+v", rpcErr, result)
	}
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway did not receive file_put request")
	}
	select {
	case <-requestCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("file_put request context was not canceled")
	}
	if !bytes.Equal(gotBody, payload) || gotLength != int64(len(payload)) {
		t.Fatalf("file_put producer body=%q Content-Length=%d", gotBody, gotLength)
	}
}
