package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// runCLIErr 运行期望失败的 CLI 命令，断言输出含指定错误码。
func runCLIErr(t *testing.T, want string, args ...string) []byte {
	t.Helper()
	out, err := exec.Command(aruBin, args...).CombinedOutput()
	if err == nil {
		t.Fatalf("expected failure containing %q, got success: %s", want, out)
	}
	if !bytes.Contains(out, []byte(want)) {
		t.Fatalf("want %q in output, got: %s", want, out)
	}
	return out
}

func acquireLeaseID(t *testing.T, gwURL, token string, args ...string) string {
	t.Helper()
	full := append([]string{"lease", "acquire", "--gateway", gwURL, "--token", token}, args...)
	raw := runCLI(t, aruBin, full...)
	var out struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.LeaseID == "" {
		t.Fatal(err, string(raw))
	}
	return out.LeaseID
}

// TestE2ELeaseMutexAndQueue 是卡面 E2E-Assertion：真实 CLI 两个进程竞争同一桌面
// 资源：第二个立即 BUSY；加 --wait 时排队，防饿死挡住浏览器插队；
// 第一个归还后按到达顺序获得租约。
func TestE2ELeaseMutexAndQueue(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "mac1:desktop,mac1:browser:work,mac1:browser:personal", "--gateway", gwURL, "--token", admin))
	agentB := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "b",
		"--resources", "mac1:desktop,mac1:browser:work", "--gateway", gwURL, "--token", admin))
	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseA := acquireLeaseID(t, gwURL, agentA.Token, "--device", "mac1", "--desktop")

	// 第二个进程立即 BUSY。
	runCLIErr(t, "BUSY", "lease", "acquire", "--device", "mac1", "--desktop", "--gateway", gwURL, "--token", agentB.Token)

	// B 带 --wait 排队；排队期间浏览器申请不插队（立即 BUSY）。
	b2 := exec.Command(aruBin, "lease", "acquire", "--device", "mac1", "--desktop", "--wait", "30s",
		"--gateway", gwURL, "--token", agentB.Token)
	var b2buf bytes.Buffer
	b2.Stdout, b2.Stderr = &b2buf, &b2buf
	if err := b2.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b2.Process != nil {
			_ = b2.Process.Kill()
			_, _ = b2.Process.Wait()
		}
	})
	time.Sleep(1200 * time.Millisecond)
	if err := b2.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("queued process exited early: %s", b2buf.String())
	}
	runCLIErr(t, "BUSY", "lease", "acquire", "--device", "mac1", "--browser", "work", "--gateway", gwURL, "--token", agentA.Token)

	// 第一个归还后 B 获得租约。
	runCLI(t, aruBin, "lease", "release", "--lease", leaseA, "--gateway", gwURL, "--token", agentA.Token)
	b2Done := make(chan error, 1)
	go func() { b2Done <- b2.Wait() }()
	select {
	case err := <-b2Done:
		if err != nil {
			t.Fatalf("queued acquire failed: %v %s", err, b2buf.String())
		}
		if !bytes.Contains(b2buf.Bytes(), []byte("lease_id")) {
			t.Fatalf("queued acquire output missing lease_id: %s", b2buf.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("queued acquire did not finish after release")
	}
}

func TestE2EMultiResourceAndPartialRelease(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "mac1:desktop,mac1:browser:work,mac1:browser:personal", "--gateway", gwURL, "--token", admin))
	agentB := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "b",
		"--resources", "mac1:desktop,mac1:browser:work", "--gateway", gwURL, "--token", admin))
	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	// 一份租约含桌面与浏览器。
	raw := runCLI(t, aruBin, "lease", "acquire", "--device", "mac1", "--desktop", "--browser", "work",
		"--gateway", gwURL, "--token", agentA.Token)
	var out struct {
		LeaseID   string   `json:"lease_id"`
		Resources []string `json:"resources"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if len(out.Resources) != 2 || out.Resources[0] != "desktop" || out.Resources[1] != "browser:work" {
		t.Fatalf("resources=%v (%s)", out.Resources, raw)
	}

	// 追加空闲资源立即成功；重复追加立即失败。
	raw = runCLI(t, aruBin, "lease", "extend", "--lease", out.LeaseID, "--add", "browser:personal",
		"--gateway", gwURL, "--token", agentA.Token)
	if !bytes.Contains(raw, []byte(`"browser:personal"`)) {
		t.Fatalf("extend output missing new resource: %s", raw)
	}
	runCLIErr(t, "BAD_REQUEST", "lease", "extend", "--lease", out.LeaseID, "--add", "desktop",
		"--gateway", gwURL, "--token", agentA.Token)

	// 部分归还桌面：租约仍持有浏览器，他人拿不到浏览器（桌面虽释放，浏览器互斥仍在）。
	raw = runCLI(t, aruBin, "lease", "release", "--lease", out.LeaseID, "--resource", "desktop",
		"--gateway", gwURL, "--token", agentA.Token)
	if !bytes.Contains(raw, []byte(`"browser:work"`)) || bytes.Contains(raw, []byte(`"desktop"`)) {
		t.Fatalf("partial release resources=%s", raw)
	}
	runCLIErr(t, "BUSY", "lease", "acquire", "--device", "mac1", "--browser", "work", "--gateway", gwURL, "--token", agentB.Token)

	// 全量归还后浏览器可被 B 获得。
	runCLI(t, aruBin, "lease", "release", "--lease", out.LeaseID, "--gateway", gwURL, "--token", agentA.Token)
	runCLI(t, aruBin, "lease", "acquire", "--device", "mac1", "--browser", "work", "--gateway", gwURL, "--token", agentB.Token)
}

func TestE2ELeaseExpiry(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin))
	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseA := acquireLeaseID(t, gwURL, agentA.Token, "--device", "mac1", "--resource", "echo", "--ttl", "1s")
	// 调用即续期：到期时间至少刷新为 TTL。
	raw := runCLI(t, aruBin, "call", "--lease", leaseA, "--resource", "echo", "--tool", "echo",
		"--params", `{"m":"x"}`, "--gateway", gwURL, "--token", agentA.Token)
	if !bytes.Contains(raw, []byte("SUCCEEDED")) {
		t.Fatalf("call=%s", raw)
	}
	time.Sleep(2 * time.Second)
	runCLIErr(t, "LEASE_EXPIRED", "lease", "renew", "--lease", leaseA, "--gateway", gwURL, "--token", agentA.Token)
	runCLIErr(t, "LEASE_EXPIRED", "call", "--lease", leaseA, "--resource", "echo", "--tool", "echo",
		"--params", `{"m":"x"}`, "--call-id", "c_after_expiry", "--gateway", gwURL, "--token", agentA.Token)
}

func TestE2EOfflineRenewDenied(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin))
	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseA := acquireLeaseID(t, gwURL, agentA.Token, "--device", "mac1", "--resource", "echo")
	// 断连（节点被杀）期间续期被拒绝（反例 6 网关部分）。
	if err := syscall.Kill(-nd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitCLIStatus(t, gwURL, admin, "mac1", "offline")
	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "renew", "--lease", leaseA, "--gateway", gwURL, "--token", agentA.Token)
	// 离线归还：立即成功并标记待回收。
	raw := runCLI(t, aruBin, "lease", "release", "--lease", leaseA, "--gateway", gwURL, "--token", agentA.Token)
	if !bytes.Contains(raw, []byte(`"reclaim_pending":true`)) {
		t.Fatalf("offline release=%s", raw)
	}
}

func TestE2EGatewayRestartExtension(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin))
	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseA := acquireLeaseID(t, gwURL, agentA.Token, "--device", "mac1", "--resource", "echo", "--ttl", "30m")
	// 心跳至少写一次存活时间戳（5 秒周期）。
	time.Sleep(6 * time.Second)

	// 杀网关并重启（同一数据目录、同一监听地址——生产上网关地址固定，
	// 节点配置的地址不变）。
	if err := syscall.Kill(-gw.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_, _ = gw.Process.Wait()
	gw2 := exec.Command(aruBin, "gateway", "run", "--listen", addr, "--data-dir", dir)
	addr2 := startAndWait(t, gw2, "listening on ")
	if addr2 != addr {
		t.Fatalf("restarted gateway addr=%s want %s", addr2, addr)
	}
	gwURL2 := gwURL
	waitCLIStatus(t, gwURL2, admin, "mac1", "online")

	// 停机不计入 TTL：租约仍在，剩余不少于 60 秒（顺延下限）且未隔离。
	raw := runCLI(t, aruBin, "lease", "get", "--lease", leaseA, "--gateway", gwURL2, "--token", agentA.Token)
	var out struct {
		ExpiresAt int64 `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if bytes.Contains(raw, []byte("reclaim_pending")) {
		t.Fatalf("restart must not quarantine a live lease: %s", raw)
	}
	remaining := time.Duration(out.ExpiresAt-time.Now().Unix()) * time.Second
	if remaining < 55*time.Second || remaining > 30*time.Minute {
		t.Fatalf("remaining after restart=%v, want ~30m (min 60s)", remaining)
	}
	// 重启后续期与调用正常。
	runCLI(t, aruBin, "lease", "renew", "--lease", leaseA, "--gateway", gwURL2, "--token", agentA.Token)
	runCLI(t, aruBin, "call", "--lease", leaseA, "--resource", "echo", "--tool", "echo",
		"--params", `{"m":"after-restart"}`, "--gateway", gwURL2, "--token", agentA.Token)
}

func tokenJSON(t *testing.T, raw []byte) struct {
	Token string `json:"token"`
} {
	t.Helper()
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Token == "" {
		t.Fatal(err, string(raw))
	}
	return out
}
