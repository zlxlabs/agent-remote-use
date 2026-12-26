package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// startGatewayCounting 启动网关并统计 lease queued 日志条数，
// 供 e2e 等待排队条目真正入队；返回网关地址与计数器指针。
func startGatewayCounting(t *testing.T, cmd *exec.Cmd) (string, *int64) {
	t.Helper()
	r, w := io.Pipe()
	cmd.Stdout, cmd.Stderr = w, w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var count int64
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if i := strings.Index(line, "listening on "); i >= 0 {
				select {
				case found <- strings.TrimSpace(line[i+len("listening on "):]):
				default:
				}
			}
			if strings.Contains(line, "lease queued") {
				atomic.AddInt64(&count, 1)
			}
		}
	}()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_, _ = cmd.Process.Wait()
		}
		_ = w.Close()
	})
	select {
	case addr := <-found:
		return "http://" + addr, &count
	case <-time.After(15 * time.Second):
		t.Fatal("timeout waiting for listening")
		return "", nil
	}
}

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

// bareLeaseID 从句柄拆出裸租约号（跨发布边界断言：节点/webbridge 会话、
// 节点目录等用裸号）。
func bareLeaseID(handle string) string {
	id, _, _ := strings.Cut(handle, ".")
	return id
}

func acquireLeaseID(t *testing.T, gwURL, token string, args ...string) string {
	t.Helper()
	full := append([]string{"lease", "acquire", "--holder", "aru-test", "--gateway", gwURL, "--token", token}, args...)
	raw := runCLI(t, aruBin, full...)
	var out struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.LeaseID == "" {
		t.Fatal(err, string(raw))
	}
	return out.LeaseID
}

// TestE2ELeaseMutexAndQueue 是卡面 E2E-Assertion：真实 CLI 两个进程竞争同一桌面
// 资源：第二个立即 BUSY；加 --wait 时排队；第一个归还后获得租约。
// （防饿死的独立验证见 TestE2EFairnessNoJump：阻塞者是浏览器而非桌面本身。）
// 第一个归还后按到达顺序获得租约。
func TestE2ELeaseMutexAndQueue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL, queuedCount := startGatewayCounting(t, gw)

	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "mac1:desktop:agent-desktop,mac1:browser:webbridge:work,mac1:browser:webbridge:personal", "--gateway", gwURL, "--token", admin))
	agentB := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "b",
		"--resources", "mac1:desktop:agent-desktop,mac1:browser:webbridge:work", "--gateway", gwURL, "--token", admin))
	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))

	nodeDir := t.TempDir()
	writeWebbridgeProfiles(t, nodeDir, "work")
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo", "--desktop-bin", fakeDesktopBin(t))
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	leaseA := acquireLeaseID(t, gwURL, agentA.Token, "--device", "mac1", "--desktop")

	// 第二个进程立即 BUSY。
	runCLIErr(t, "BUSY", "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--desktop", "--gateway", gwURL, "--token", agentB.Token)

	// B 带 --wait 排队；排队期间浏览器申请不插队（立即 BUSY）。
	b2 := exec.Command(aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--desktop", "--wait", "30s",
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
	waitQueuedCount(t, queuedCount, 1)
	if err := b2.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("queued process exited early: %s", b2buf.String())
	}
	runCLIErr(t, "BUSY", "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "webbridge:work", "--gateway", gwURL, "--token", agentA.Token)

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

// TestE2EFairnessNoJump 是防饿死的真实 CLI 可达场景：X 持 browser:webbridge:work，
// Y --wait 排队等桌面（被 browser:webbridge:work 互斥拦下）；Z 申请空闲且不冲突的
// browser:webbridge:personal：无 --wait 立即 BUSY，带 --wait 排到 Y 之后；
// X 归还后 Y 拿桌面，Y 归还后才轮到 Z。
// TestE2EFairnessNoJump 是防饿死的真实 CLI 可达场景：X 持 browser:webbridge:work，
// Y --wait 排队等桌面（被 browser:webbridge:work 互斥拦下）；Z 申请空闲且不冲突的
// browser:webbridge:personal：无 --wait 立即 BUSY，带 --wait 排到 Y 之后；
// X 归还后 Y 拿桌面，Y 归还后才轮到 Z。
func waitQueuedCount(t *testing.T, count *int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for atomic.LoadInt64(count) < want {
		if time.Now().After(deadline) {
			t.Fatalf("queue count = %d, want at least %d", atomic.LoadInt64(count), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestE2EFairnessNoJump(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL, queuedCount := startGatewayCounting(t, gw)

	xTok := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "x",
		"--resources", "mac1:browser:webbridge:work", "--gateway", gwURL, "--token", admin))
	yTok := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "y",
		"--resources", "mac1:desktop:agent-desktop", "--gateway", gwURL, "--token", admin))
	zTok := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "z",
		"--resources", "mac1:browser:webbridge:personal", "--gateway", gwURL, "--token", admin))
	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))
	nodeDir := t.TempDir()
	writeWebbridgeProfiles(t, nodeDir, "work", "personal")
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo", "--desktop-bin", fakeDesktopBin(t))
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:personal", "")
	leaseX := acquireLeaseID(t, gwURL, xTok.Token, "--device", "mac1", "--browser", "webbridge:work")

	// Y --wait 排队等桌面（被 X 的 browser:webbridge:work 互斥拦下）。
	yProc := exec.Command(aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--desktop", "--wait", "30s",
		"--gateway", gwURL, "--token", yTok.Token)
	var yBuf bytes.Buffer
	yProc.Stdout, yProc.Stderr = &yBuf, &yBuf
	if err := yProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if yProc.Process != nil {
			_ = yProc.Process.Kill()
			_, _ = yProc.Process.Wait()
		}
	})
	// 等 Y 真正入队（网关打出 lease queued 日志），否则 Z 可能抢先到达。
	waitQueuedCount(t, queuedCount, 1)
	// Z 无 --wait：空闲且不冲突的 profile 必须被防饿死拦下，立即 BUSY。
	runCLIErr(t, "BUSY", "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "webbridge:personal", "--gateway", gwURL, "--token", zTok.Token)

	// Z 带 --wait 排到 Y 之后（Y 未被授予前 Z 不会拿到）。
	zProc := exec.Command(aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "webbridge:personal", "--wait", "30s",
		"--gateway", gwURL, "--token", zTok.Token)
	var zBuf bytes.Buffer
	zProc.Stdout, zProc.Stderr = &zBuf, &zBuf
	if err := zProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if zProc.Process != nil {
			_ = zProc.Process.Kill()
			_, _ = zProc.Process.Wait()
		}
	})
	waitQueuedCount(t, queuedCount, 2)
	for _, p := range []*exec.Cmd{yProc, zProc} {
		if err := p.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("queued process exited early: y=%s z=%s", yBuf.String(), zBuf.String())
		}
	}

	// X 归还后 Y 拿到桌面；Z 仍在队（桌面互斥）。
	runCLI(t, aruBin, "lease", "release", "--lease", leaseX, "--gateway", gwURL, "--token", xTok.Token)
	yDone := make(chan error, 1)
	go func() { yDone <- yProc.Wait() }()
	select {
	case err := <-yDone:
		if err != nil {
			t.Fatalf("y acquire failed: %v %s", err, yBuf.String())
		}
		if !bytes.Contains(yBuf.Bytes(), []byte(`"desktop:agent-desktop"`)) {
			t.Fatalf("y want desktop, got %s", yBuf.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("y did not get desktop after x released")
	}
	if err := zProc.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("z granted while desktop still held: %s", zBuf.String())
	}

	// Y 归还后才轮到 Z。
	yOut := struct {
		LeaseID string `json:"lease"`
	}{}
	if err := json.Unmarshal(yBuf.Bytes(), &yOut); err != nil || yOut.LeaseID == "" {
		t.Fatal(err, string(yBuf.Bytes()))
	}
	runCLI(t, aruBin, "lease", "release", "--lease", yOut.LeaseID, "--gateway", gwURL, "--token", yTok.Token)
	zDone := make(chan error, 1)
	go func() { zDone <- zProc.Wait() }()
	select {
	case err := <-zDone:
		if err != nil {
			t.Fatalf("z acquire failed: %v %s", err, zBuf.String())
		}
		if !bytes.Contains(zBuf.Bytes(), []byte(`"browser:webbridge:personal"`)) {
			t.Fatalf("z want browser:webbridge:personal, got %s", zBuf.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("z did not get browser:webbridge:personal after y released")
	}
}

func TestE2EMultiResourceAndPartialRelease(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "mac1:desktop:agent-desktop,mac1:browser:webbridge:work,mac1:browser:webbridge:personal", "--gateway", gwURL, "--token", admin))
	agentB := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "b",
		"--resources", "mac1:desktop:agent-desktop,mac1:browser:webbridge:work", "--gateway", gwURL, "--token", admin))
	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))
	nodeDir := t.TempDir()
	writeWebbridgeProfiles(t, nodeDir, "work", "personal")
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo", "--desktop-bin", fakeDesktopBin(t))
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	// 一份租约含桌面与浏览器。
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:personal", "")
	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--desktop", "--browser", "webbridge:work",
		"--gateway", gwURL, "--token", agentA.Token)
	var out struct {
		LeaseID   string   `json:"lease"`
		Resources []string `json:"resources"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if len(out.Resources) != 2 || out.Resources[0] != "desktop:agent-desktop" || out.Resources[1] != "browser:webbridge:work" {
		t.Fatalf("resources=%v (%s)", out.Resources, raw)
	}

	// 追加空闲资源立即成功；重复追加立即失败。
	raw = runCLI(t, aruBin, "lease", "extend", "--lease", out.LeaseID, "--add", "browser:webbridge:personal",
		"--gateway", gwURL, "--token", agentA.Token)
	if !bytes.Contains(raw, []byte(`"browser:webbridge:personal"`)) {
		t.Fatalf("extend output missing new resource: %s", raw)
	}
	runCLIErr(t, "BAD_REQUEST", "lease", "extend", "--lease", out.LeaseID, "--add", "desktop:agent-desktop",
		"--gateway", gwURL, "--token", agentA.Token)

	// 部分归还桌面：租约仍持有浏览器，他人拿不到浏览器（桌面虽释放，浏览器互斥仍在）。
	raw = runCLI(t, aruBin, "lease", "release", "--lease", out.LeaseID, "--resource", "desktop:agent-desktop",
		"--gateway", gwURL, "--token", agentA.Token)
	if !bytes.Contains(raw, []byte(`"browser:webbridge:work"`)) || bytes.Contains(raw, []byte(`"desktop:agent-desktop"`)) {
		t.Fatalf("partial release resources=%s", raw)
	}
	runCLIErr(t, "BUSY", "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "webbridge:work", "--gateway", gwURL, "--token", agentB.Token)

	// 全量归还后等待回收完成，再由 B 获取浏览器。
	runCLI(t, aruBin, "lease", "release", "--lease", out.LeaseID, "--gateway", gwURL, "--token", agentA.Token)
	againLeaseID := waitAvailableAgain(t, gwURL, agentB.Token, "mac1", "browser:webbridge:work")
	if againLeaseID == out.LeaseID {
		t.Fatalf("expected a new lease after reclaim, got old lease %s", againLeaseID)
	}
}

// TestE2ELeaseExpiry 已删除（CI 竞速 flaky：--ttl 1s 的调用依赖真实墙钟在 1s 内
// 到达网关，slow runner 下先 LEASE_EXPIRED；再用 sleep 2s 等过期）。两个被锁行为
// 的等价覆盖在 gateway 包，均不依赖真实时间流逝：
//   调用即续期：gateway/routes_lease_test.go TestExtendRenewKeepBaselineTTL、
//   gateway/lease_test.go TestCallRenewsLease。
//   过期后 renew/call 返回 LEASE_EXPIRED：gateway/lease_test.go
//   TestRenewExpiryAndCallRenewal（直改 expires_at 配合 lease.Clock 接口）、
//   gateway/routes_lease_test.go TestExpiredLeaseRenewLEASE_EXPIRED。
// 真实入口的 CLI --ttl 传参由 TestE2EGatewayRestartExtension 覆盖；call→SUCCEEDED
// 由 TestE2EAcquireCallRelease 等 e2e 覆盖。

func TestE2EOfflineRenewDenied(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	// 只读观察持久化心跳实际推进，确保重启使用新鲜时间戳。
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "aru.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var initial, current int64
	if err := db.QueryRow(`SELECT value FROM gateway_state WHERE key = 'last_alive'`).Scan(&initial); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for current <= initial {
		if time.Now().After(deadline) {
			t.Fatalf("last_alive did not advance beyond %d", initial)
		}
		time.Sleep(50 * time.Millisecond)
		if err := db.QueryRow(`SELECT value FROM gateway_state WHERE key = 'last_alive'`).Scan(&current); err != nil {
			t.Fatal(err)
		}
	}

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
