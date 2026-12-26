package gateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
)

func TestHealthzLivenessAndV1AuthPreserved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := Init(dir); err != nil {
		t.Fatal(err)
	}
	g, err := Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(func() {
		srv.Close()
		_ = g.Close()
	})

	client := srv.Client()

	resp, err := client.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want %d (body=%q)", resp.StatusCode, http.StatusOK, body)
	}
	if !bytes.Equal(body, []byte("ok")) {
		t.Fatalf("GET /healthz body = %q, want %q", body, "ok")
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("GET /healthz Content-Type = %q, want text/plain", ct)
	}

	// 同一服务器不带令牌访问既有 /v1/ 端点仍被拒，确认未意外绕过认证。
	v1Resp, err := client.Get(srv.URL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	v1Body, err := io.ReadAll(v1Resp.Body)
	v1Resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if v1Resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /v1/status status = %d, want %d (body=%q)", v1Resp.StatusCode, http.StatusUnauthorized, v1Body)
	}

	// 非 GET 方法不允许访问 /healthz。
	postResp, err := client.Post(srv.URL+"/healthz", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz status = %d, want %d", postResp.StatusCode, http.StatusMethodNotAllowed)
	}
}
