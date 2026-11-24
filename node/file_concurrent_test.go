package node

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func waitFileSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestFetchDifferentFilesDownloadInParallel(t *testing.T) {
	contents := map[string][]byte{
		"f_a": []byte("first-large-file-content"),
		"f_b": []byte("second-large-file-content"),
	}
	started := map[string]chan struct{}{"f_a": make(chan struct{}, 2), "f_b": make(chan struct{}, 2)}
	release := make(chan struct{})
	var mu sync.Mutex
	gets := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Path[len("/v1/node/files/"):]
		content := contents[id]
		sum := sha256.Sum256(content)
		w.Header().Set("X-ARU-File-Name", id+".bin")
		w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-ARU-Size", fmt.Sprint(len(content)))
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		mu.Lock()
		gets[id]++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		started[id] <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(content)
	}))
	defer srv.Close()
	n := newNodeForTest(t, srv.URL, nil)
	grantLease(n, "L1")
	type fetchResult struct {
		path string
		err  error
	}
	fetch := func(id string) <-chan fetchResult {
		done := make(chan fetchResult, 1)
		go func() {
			path, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1", Device: "mac1"}, id)
			done <- fetchResult{path: path, err: err}
		}()
		return done
	}
	first := fetch("f_a")
	waitFileSignal(t, started["f_a"], "first file request")
	second := fetch("f_b")
	waitFileSignal(t, started["f_b"], "second file request before releasing first")
	close(release)
	for id, done := range map[string]<-chan fetchResult{"f_a": first, "f_b": second} {
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("fetch %s: %v", id, got.err)
			}
			content, err := os.ReadFile(got.path)
			if err != nil || string(content) != string(contents[id]) {
				t.Fatalf("fetch %s saved=%q err=%v", id, content, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("fetch %s did not finish", id)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if gets["f_a"] != 1 || gets["f_b"] != 1 {
		t.Fatalf("GET counts=%v, want one request per independent file", gets)
	}
}

func TestFetchSameFileUsesOneInFlightRequest(t *testing.T) {
	content := []byte("single shared download payload")
	sum := sha256.Sum256(content)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var mu sync.Mutex
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gets++
		mu.Unlock()
		w.Header().Set("X-ARU-File-Name", "shared.bin")
		w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-ARU-Size", fmt.Sprint(len(content)))
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(content)
	}))
	defer srv.Close()
	n := newNodeForTest(t, srv.URL, nil)
	grantLease(n, "L1")
	type result struct {
		path string
		err  error
	}
	fetch := func() <-chan result {
		done := make(chan result, 1)
		go func() {
			path, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1", Device: "mac1"}, "f_shared")
			done <- result{path: path, err: err}
		}()
		return done
	}
	first := fetch()
	waitFileSignal(t, started, "shared file request")
	second := fetch()
	close(release)
	var paths []string
	for _, done := range []<-chan result{first, second} {
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatal(got.err)
			}
			paths = append(paths, got.path)
		case <-time.After(2 * time.Second):
			t.Fatal("coalesced fetch did not finish")
		}
	}
	mu.Lock()
	count := gets
	mu.Unlock()
	if count != 1 || paths[0] != paths[1] {
		t.Fatalf("GET count=%d paths=%v, want one shared request and path", count, paths)
	}
}

func TestFetchSameFileAcrossLeasesDoesNotShareFlight(t *testing.T) {
	content := []byte("lease isolated")
	sum := sha256.Sum256(content)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var mu sync.Mutex
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gets++
		mu.Unlock()
		w.Header().Set("X-ARU-File-Name", "same.bin")
		w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-ARU-Size", fmt.Sprint(len(content)))
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(content)
	}))
	defer srv.Close()
	n := newNodeForTest(t, srv.URL, nil)
	grantLease(n, "L1")
	grantLease(n, "L2")
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() {
		_, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1", Device: "mac1"}, "f_same")
		first <- err
	}()
	waitFileSignal(t, started, "first lease download")
	go func() {
		_, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L2", Device: "mac1"}, "f_same")
		second <- err
	}()
	waitFileSignal(t, started, "second lease download before release")
	close(release)
	for _, done := range []<-chan error{first, second} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("lease-scoped download did not finish")
		}
	}
	mu.Lock()
	count := gets
	mu.Unlock()
	if count != 2 {
		t.Fatalf("GET count=%d want independent lease downloads=2", count)
	}
}

func TestUploadsRejectGatewayHashOrSizeMismatch(t *testing.T) {
	artifact := []byte("artifact bytes")
	result := []byte("large result bytes")
	resultSum := sha256.Sum256(result)
	var mu sync.Mutex
	var gotArtifact, gotResult []byte
	var artifactLength, resultLength int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/node/files":
			gotArtifact, artifactLength = body, r.ContentLength
			_, _ = fmt.Fprintf(w, `{"file_id":"f_artifact","sha256":"bad","size":%d}`, len(body))
		case "/v1/node/results":
			gotResult, resultLength = body, r.ContentLength
			_, _ = fmt.Fprintf(w, `{"file_id":"f_result","sha256":%q,"size":%d}`, hex.EncodeToString(resultSum[:]), len(body)+1)
		}
	}))
	defer srv.Close()
	n := newNodeForTest(t, srv.URL, nil)
	path := filepath.Join(t.TempDir(), "report.xlsx")
	if err := os.WriteFile(path, artifact, 0o600); err != nil {
		t.Fatal(err)
	}
	env := &callEnv{n: n, LeaseID: "L1", Resource: "echo", CallID: "c_upload"}
	if _, err := n.uploadArtifact(env, path); err == nil || !strings.Contains(err.Error(), proto.FILE_HASH_MISMATCH) {
		t.Fatalf("artifact mismatch error=%v, want FILE_HASH_MISMATCH", err)
	}
	if _, err := n.uploadLargeResult(env, result); err == nil || !strings.Contains(err.Error(), proto.FILE_HASH_MISMATCH) {
		t.Fatalf("result mismatch error=%v, want FILE_HASH_MISMATCH", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if string(gotArtifact) != string(artifact) || artifactLength != int64(len(artifact)) {
		t.Fatalf("artifact producer payload=%q content-length=%d", gotArtifact, artifactLength)
	}
	if string(gotResult) != string(result) || resultLength != int64(len(result)) {
		t.Fatalf("result producer payload=%q content-length=%d", gotResult, resultLength)
	}
}
