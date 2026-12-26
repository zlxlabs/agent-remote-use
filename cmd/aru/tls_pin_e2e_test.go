package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/gateway"
)

// startGatewayTLS 起一个 --tls 网关，返回 https URL 与启动日志里的 pin。
// startAndWait 的通用 helper 只能截单个 needle，这里同时要地址与 pin 两行。
func startGatewayTLS(t *testing.T, dir string) (gwURL, pin string, cmd *exec.Cmd) {
	t.Helper()
	cmd = exec.Command(aruBin, "gateway", "run", "--tls", "--listen", "127.0.0.1:0", "--data-dir", dir)
	r, w := io.Pipe()
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	addrCh := make(chan string, 1)
	pinCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if i := strings.Index(line, "tls pin="); i >= 0 {
				select {
				case pinCh <- strings.TrimSpace(line[i+len("tls pin="):]):
				default:
				}
			}
			if i := strings.Index(line, "listening on "); i >= 0 {
				addr := strings.TrimSpace(line[i+len("listening on "):])
				if j := strings.IndexByte(addr, ' '); j >= 0 {
					addr = addr[:j]
				}
				select {
				case addrCh <- addr:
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
	case a := <-addrCh:
		gwURL = "https://" + a
	case <-time.After(15 * time.Second):
		t.Fatal("timeout waiting for tls gateway listening line")
	}
	select {
	case pin = <-pinCh:
	case <-time.After(15 * time.Second):
		t.Fatal("timeout waiting for tls pin line")
	}
	return gwURL, pin, cmd
}

func killProc(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	}
}

// nodeExitDeadline 是节点错误 pin 用例的退出期限：pin 不匹配是配置性
// 错误，节点应立即退出；期限到仍未退出说明 WS 未走 pinned transport
// （主脑注入复现的失败模式），测试自己报可读失败。
const nodeExitDeadline = 30 * time.Second

// countingHandler 是错误身份 TLS 服务端的 handler：统计 TLS 握手成功后真正
// 到达 HTTP 层的请求数。错误 pin 时必须为 0——令牌（Authorization 头）从未
// 发出的服务端侧证据，不是客户端错误回显。
type countingHandler struct{ hits atomic.Int64 }

func (h *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.hits.Add(1)
	w.WriteHeader(http.StatusInternalServerError)
}

// startWrongIdentityServer 用另一份身份起 TLS 服务器（复用生产身份生成代码，
// 不在测试里手搓密码逻辑），模拟「连错了网关 / 网关身份已重建」。
func startWrongIdentityServer(t *testing.T) (baseURL string, hits *atomic.Int64) {
	t.Helper()
	certDir := t.TempDir()
	cert, err := gateway.EnsureTLSIdentity(certDir)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
	h := &countingHandler{}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "https://" + ln.Addr().String(), &h.hits
}

// identityPin 生成一份独立身份并返回其 pin（不起网关进程：pin 只是字符串，
// 错误 pin 场景只需要一个「正确格式、不匹配目标服务器」的值）。
func identityPin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, err := gateway.EnsureTLSIdentity(dir); err != nil {
		t.Fatal(err)
	}
	pin, err := gateway.TLSPin(dir)
	if err != nil {
		t.Fatal(err)
	}
	return pin
}

func mustContain(t *testing.T, out []byte, needle string) {
	t.Helper()
	if !bytes.Contains(out, []byte(needle)) {
		t.Fatalf("output missing %q:\n%s", needle, out)
	}
}

// waitStatusTLS 轮询设备状态（带 --gateway-pin 的 TLS 版；waitCLIStatus 是
// Scope 外的既有 helper，不在本卡修改范围）。
func waitStatusTLS(t *testing.T, gwURL, token, pin, name, status string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("device %s never %s", name, status)
		case <-tick.C:
			out, err := exec.Command(aruBin, "status", "--gateway", gwURL,
				"--token", token, "--gateway-pin", pin).CombinedOutput()
			if err != nil {
				continue
			}
			var parsed struct {
				Devices []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"devices"`
			}
			if json.Unmarshal(out, &parsed) != nil {
				continue
			}
			for _, d := range parsed.Devices {
				if d.Name == name && d.Status == status {
					return
				}
			}
		}
	}
}

// TestE2EGatewayTLSPinHappyPath 从真实入口走全链路：网关 --tls 服务，
// tls-pin 命令输出与网关身份一致且重启不变；客户端与节点带正确 pin 时，
// HTTPS API、节点 WSS、文件上传与下载全部成功。
func TestE2EGatewayTLSPinHappyPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))

	_, pin1, gw1 := startGatewayTLS(t, dir)
	tlsPinOut := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "tls-pin", "--data-dir", dir)))
	if tlsPinOut != pin1 {
		t.Fatalf("tls-pin = %q, gateway log pin = %q", tlsPinOut, pin1)
	}
	// 重启后身份复用：pin 不变（改坏 EnsureTLSIdentity 的复用分支时红）。
	killProc(t, gw1)
	gwURL2, pin2, _ := startGatewayTLS(t, dir)
	if pin2 != pin1 {
		t.Fatalf("pin changed after restart: %s != %s", pin2, pin1)
	}
	gwURL := gwURL2

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin2)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin2)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil {
		t.Fatal(err, string(devRaw))
	}

	// 节点经 WSS + pin 上线；开 TLS 后所有 CLI 调用（含 admin 建令牌）都走
	// 同一 pin：无 pin + https 时走系统 CA，自签身份会被拒（设计本意）。
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--gateway-pin", pin2, "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin2, "mac1", "online")

	// API：申请（HTTPS + pin）。
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--gateway", gwURL, "--token", agentOut.Token, "--gateway-pin", pin2)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}

	// 调用 echo（节点侧经同一 pin 完成上游调用）。
	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"message":"tls-pin-hello"}`, "--call-id", "c_tls_1",
		"--gateway", gwURL, "--token", agentOut.Token, "--gateway-pin", pin2)
	var callOut struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("call status=%s body=%s", callOut.Status, callRaw)
	}

	// 文件上传 + 下载往返。
	src := filepath.Join(t.TempDir(), "tls-up.bin")
	payload := []byte("tls pin round trip payload")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	putRaw := runCLI(t, aruBin, "file", "put", src, "--lease", leaseOut.LeaseID,
		"--gateway", gwURL, "--token", agentOut.Token, "--gateway-pin", pin2)
	var putOut struct {
		FileID string `json:"file_id"`
	}
	if err := json.Unmarshal(putRaw, &putOut); err != nil || putOut.FileID == "" {
		t.Fatal(err, string(putRaw))
	}
	dst := filepath.Join(t.TempDir(), "tls-down.bin")
	runCLI(t, aruBin, "file", "get", putOut.FileID, "--out", dst,
		"--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token, "--gateway-pin", pin2)
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("downloaded bytes mismatch: %d vs %d", len(got), len(payload))
	}

	runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID,
		"--gateway", gwURL, "--token", agentOut.Token, "--gateway-pin", pin2)
}

// TestE2ETLSPinMismatchFourChannelsZeroRequests 四路（API、节点 WS、上传、
// 下载）各自在 TLS 层失败并返回 GATEWAY_PIN_MISMATCH；错误身份服务端统计的
// HTTP 请求数为 0——Authorization 头从未发出（改坏任一通道的 transport 接线、
// 或引入回退明文时红）。
func TestE2ETLSPinMismatchFourChannelsZeroRequests(t *testing.T) {
	t.Parallel()
	pin := identityPin(t)
	wrongURL, hits := startWrongIdentityServer(t)
	upSrc := filepath.Join(t.TempDir(), "up.bin")
	if err := os.WriteFile(upSrc, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1) API。
	out := runExpectFail(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "d1", "--resource", "echo",
		"--gateway", wrongURL, "--token", "tok", "--gateway-pin", pin)
	mustContain(t, out, "GATEWAY_PIN_MISMATCH")

	// 2) 文件上传。
	out = runExpectFail(t, aruBin, "file", "put", upSrc, "--lease", "L1",
		"--gateway", wrongURL, "--token", "tok", "--gateway-pin", pin)
	mustContain(t, out, "GATEWAY_PIN_MISMATCH")

	// 3) 文件下载。
	out = runExpectFail(t, aruBin, "file", "get", "fid", "--out", filepath.Join(t.TempDir(), "down.bin"),
		"--lease", "L1", "--gateway", wrongURL, "--token", "tok", "--gateway-pin", pin)
	mustContain(t, out, "GATEWAY_PIN_MISMATCH")

	// 4) 节点 WebSocket：pin 不匹配是配置性错误，进程直接失败退出（不进入
	// 重连循环），stderr 带错误码。带期限执行：若节点未在期限内退出（说明
	// WS 拨号没有走 pinned transport，拿到 x509 错误进入重连循环挂死），
	// 报出可读失败并附已收集输出，而不是挂满包级 10 分钟超时。
	nodeCtx, nodeCancel := context.WithTimeout(context.Background(), nodeExitDeadline)
	defer nodeCancel()
	nodeCmd := exec.CommandContext(nodeCtx, aruBin, "node", "run", "--gateway", wrongURL,
		"--token", "tok", "--device", "d1", "--gateway-pin", pin,
		"--data-dir", t.TempDir(), "--enable-echo")
	nodeOut, nerr := nodeCmd.CombinedOutput()
	if nodeCtx.Err() != nil {
		t.Fatalf("node did not exit on pin mismatch within %s (websocket dial may not use the pinned transport):\n%s", nodeExitDeadline, nodeOut)
	}
	if nerr == nil {
		t.Fatalf("node run with wrong pin succeeded:\n%s", nodeOut)
	}
	mustContain(t, nodeOut, "GATEWAY_PIN_MISMATCH")

	if got := hits.Load(); got != 0 {
		t.Fatalf("wrong-identity server received %d HTTP requests, want 0 (token must never be sent)", got)
	}
}

// TestE2ETLSPinRequiresHTTPSNoRequest 设 pin 但网关是 http://：构造期报
// GATEWAY_PIN_REQUIRES_HTTPS，对端明文监听者一个连接都收不到。
func TestE2ETLSPinRequiresHTTPSNoRequest(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepts atomic.Int64
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			accepts.Add(1)
			_ = c.Close()
		}
	}()
	plainURL := "http://" + ln.Addr().String()
	pin := "sha256:" + strings.Repeat("ab", 32)

	out := runExpectFail(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "d1", "--resource", "echo",
		"--gateway", plainURL, "--token", "tok", "--gateway-pin", pin)
	mustContain(t, out, "GATEWAY_PIN_REQUIRES_HTTPS")

	nodeOut, nerr := exec.Command(aruBin, "node", "run", "--gateway", plainURL,
		"--token", "tok", "--device", "d1", "--gateway-pin", pin,
		"--data-dir", t.TempDir()).CombinedOutput()
	if nerr == nil {
		t.Fatalf("node run with pin + http succeeded:\n%s", nodeOut)
	}
	mustContain(t, nodeOut, "GATEWAY_PIN_REQUIRES_HTTPS")

	if got := accepts.Load(); got != 0 {
		t.Fatalf("plain listener got %d connections, want 0", got)
	}
}

// TestE2ETLSPinInvalidFormat 非法 pin 在客户端本地即拒绝（GATEWAY_PIN_INVALID）。
func TestE2ETLSPinInvalidFormat(t *testing.T) {
	t.Parallel()
	out := runExpectFail(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "d1", "--resource", "echo",
		"--gateway", "https://127.0.0.1:1", "--token", "tok", "--gateway-pin", "sha256:tooshort")
	mustContain(t, out, "GATEWAY_PIN_INVALID")

	nodeOut, nerr := exec.Command(aruBin, "node", "run", "--gateway", "https://127.0.0.1:1",
		"--token", "tok", "--device", "d1", "--gateway-pin", "nothex",
		"--data-dir", t.TempDir()).CombinedOutput()
	if nerr == nil {
		t.Fatalf("node run with invalid pin succeeded:\n%s", nodeOut)
	}
	mustContain(t, nodeOut, "GATEWAY_PIN_INVALID")
}

// TestE2EGatewayTLSPinRequiresIdentity tls-pin 是只读查询：身份不存在时
// 非零退出并说明要先跑 gateway run --tls（不隐式生成身份）。
func TestE2EGatewayTLSPinRequiresIdentity(t *testing.T) {
	t.Parallel()
	out := runExpectFail(t, aruBin, "gateway", "tls-pin", "--data-dir", t.TempDir())
	mustContain(t, out, "no gateway TLS identity")
}
