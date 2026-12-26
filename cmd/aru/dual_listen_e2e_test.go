package main

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
)

// startGatewayDualListen 起一个 --listen <A> --listen-tls <B> 网关（真实
// 入口进程，与 tls_pin_e2e_test.go 的起法一致），返回 HTTP 地址、TLS 地址
// 与启动日志里的 pin。gateway.Run 串行 listen 并按序打日志：tls pin= 行
// 在第二个 listening on 之前，用 pin 行分界区分两个地址。
func startGatewayDualListen(t *testing.T, dir string) (httpAddr, tlsAddr, pin string) {
	t.Helper()
	cmd := exec.Command(aruBin, "gateway", "run",
		"--listen", "127.0.0.1:0", "--listen-tls", "127.0.0.1:0", "--data-dir", dir)
	r, w := io.Pipe()
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	type startup struct{ http, tls, pin string }
	ch := make(chan startup, 1)
	go func() {
		var s startup
		pinSeen := false
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if i := strings.Index(line, "tls pin="); i >= 0 {
				s.pin = strings.TrimSpace(line[i+len("tls pin="):])
				pinSeen = true
			}
			if i := strings.Index(line, "listening on "); i >= 0 {
				addr := strings.TrimSpace(line[i+len("listening on "):])
				if j := strings.IndexByte(addr, ' '); j >= 0 {
					addr = addr[:j]
				}
				if pinSeen {
					s.tls = addr
				} else if s.http == "" {
					s.http = addr
				}
			}
			if s.http != "" && s.tls != "" && s.pin != "" {
				select {
				case ch <- s:
				default:
				}
			}
		}
	}()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killProc(t, cmd) })
	select {
	case s := <-ch:
		return s.http, s.tls, s.pin
	case <-time.After(15 * time.Second):
		t.Fatal("timeout waiting for dual-listen gateway startup lines")
		return "", "", ""
	}
}

// TestE2EGatewayDualListen 同一网关进程 --listen（HTTP）与 --listen-tls
// （HTTPS）并存（#238 迁移场景）：TLS 口带正确 pin 的真实 HTTPS 请求成功、
// 错误 pin 在 TLS 层被拒；HTTP 口纯明文请求成功；两口同一数据库——HTTPS
// 口建设的备在 HTTP 口立即可读；TLS 口 pin 与 gateway tls-pin 输出一致。
// 改坏 Run 的 TLS 分流（--listen-tls 未包 TLS）、两口共享状态断裂或缺参
// 校验时红。
func TestE2EGatewayDualListen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	httpAddr, tlsAddr, pin := startGatewayDualListen(t, dir)

	tlsPinOut := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "tls-pin", "--data-dir", dir)))
	if tlsPinOut != pin {
		t.Fatalf("tls-pin = %q, gateway log pin = %q", tlsPinOut, pin)
	}

	pinned, err := tlspin.PinnedHTTPClient("https://"+tlsAddr, pin, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	// TLS 口带正确 pin：真实 HTTPS 请求 200（改坏 --listen-tls 的 TLS 包装时红）。
	req, err := http.NewRequest("GET", "https://"+tlsAddr+"/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	resp, err := pinned.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("https /v1/status = %d body=%s", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte(`"devices"`)) {
		t.Fatalf("https /v1/status body missing devices: %s", body)
	}

	// HTTP 口纯明文：同一端点 200（改坏 --listen 的纯 HTTP 语义时红）。
	plain := &http.Client{Timeout: 10 * time.Second}
	req, err = http.NewRequest("GET", "http://"+httpAddr+"/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	resp, err = plain.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("http /v1/status = %d body=%s", resp.StatusCode, body)
	}
	if !bytes.Contains(body, []byte(`"devices"`)) {
		t.Fatalf("http /v1/status body missing devices: %s", body)
	}

	// 同一数据库：HTTPS 口建设备，HTTP 口立即可读（两口各有一套独立 DB 时红）。
	req, err = http.NewRequest("POST", "https://"+tlsAddr+"/v1/admin/devices", strings.NewReader(`{"name":"dual-dev"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	req.Header.Set("Content-Type", "application/json")
	resp, err = pinned.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("https /v1/admin/devices = %d body=%s", resp.StatusCode, body)
	}
	req, err = http.NewRequest("GET", "http://"+httpAddr+"/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	resp, err = plain.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Contains(body, []byte(`"dual-dev"`)) {
		t.Fatalf("http /v1/status does not show device created via https port: %s", body)
	}

	// TLS 口错误 pin：握手即拒，GATEWAY_PIN_MISMATCH（请求与令牌从未发出）。
	wrong, err := tlspin.PinnedHTTPClient("https://"+tlsAddr, "sha256:"+strings.Repeat("ab", 32), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = wrong.Get("https://" + tlsAddr + "/v1/status"); err == nil || !strings.Contains(err.Error(), "GATEWAY_PIN_MISMATCH") {
		t.Fatalf("wrong pin: want GATEWAY_PIN_MISMATCH, got err=%v", err)
	}
}

// TestE2EGatewayRunRequiresListenOrTLS --listen 与 --listen-tls 都不给时
// 非零退出，错误说明两类监听地址（改坏缺参校验或静默空启动时红）。
func TestE2EGatewayRunRequiresListenOrTLS(t *testing.T) {
	t.Parallel()
	out := runExpectFail(t, aruBin, "gateway", "run", "--data-dir", t.TempDir())
	if !bytes.Contains(out, []byte("BAD_REQUEST")) || !bytes.Contains(out, []byte("--listen-tls")) {
		t.Fatalf("want BAD_REQUEST mentioning --listen-tls, got:\n%s", out)
	}
}
