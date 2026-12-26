package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// execE2EEnv 拉起 gateway + node（--allow-exec）并建好令牌，
// 返回 (gwURL, execAgentToken, noCapAgentToken, nodeDir)。
func execE2EEnv(t *testing.T) (string, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	execAgent := mustAgentToken(t, gwURL, admin, "u1", "mac1:desktop:agent-desktop,mac1:exec", "exec")
	noCapAgent := mustAgentToken(t, gwURL, admin, "u1", "mac1:desktop:agent-desktop,mac1:exec", "")

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", mustDeviceToken(t, gwURL, admin, "mac1"),
		"--device", "mac1", "--data-dir", nodeDir, "--allow-exec",
		"--desktop-bin", fakeDesktopBin(t))
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	return gwURL, execAgent, noCapAgent, nodeDir
}

func mustAgentToken(t *testing.T, gw, admin, user, resources, caps string) string {
	t.Helper()
	args := []string{"admin", "token", "create", "--kind", "agent", "--user", user,
		"--resources", resources, "--gateway", gw, "--token", admin}
	if caps != "" {
		args = append(args, "--capabilities", caps)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, args...), &out); err != nil || out.Token == "" {
		t.Fatalf("agent token: %v", err)
	}
	return out.Token
}

func mustDeviceToken(t *testing.T, gw, admin, name string) string {
	t.Helper()
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "admin", "device", "add", "--name", name, "--gateway", gw, "--token", admin), &out); err != nil || out.Token == "" {
		t.Fatalf("device token: %v", err)
	}
	return out.Token
}

func acquireExecLease(t *testing.T, gw, token string) string {
	t.Helper()
	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--desktop", "--resource", "exec", "--gateway", gw, "--token", token)
	var out struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.LeaseID == "" {
		t.Fatal(err, string(raw))
	}
	return out.LeaseID
}

// 真实 CLI aru exec 经网关和节点启动真实子进程：argv[0] 的 aru-file 占位符
// 换成绝对路径并执行、工作目录是租约目录、aru-secret 占位符换真值执行且
// 审计只存 HMAC、evidence 包含这次调用与文件 SHA-256。
// 改坏 exec 适配器、authorize 注入、审计打码或 evidence 打包的任何一环都会红。
func TestE2EExecEvidence(t *testing.T) {
	t.Parallel()
	gwURL, execAgent, noCapAgent, nodeDir := execE2EEnv(t)
	leaseID := acquireExecLease(t, gwURL, execAgent)

	// 上传可执行脚本（argv[0] 占位）与一个数据文件（中间参数占位）。
	script := filepath.Join(t.TempDir(), "hello.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho SCRIPT-RAN\npwd\ncat \"$1\"\nprintf '%s' \"$2\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(t.TempDir(), "payload.txt")
	if err := os.WriteFile(data, []byte("PAYLOAD-CONTENT-42"), 0o600); err != nil {
		t.Fatal(err)
	}
	var upScript, upData struct {
		FileID string `json:"file_id"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "file", "put", script, "--executable", "--resource", "exec", "--lease", leaseID, "--gateway", gwURL, "--token", execAgent), &upScript); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "file", "put", data, "--resource", "exec", "--lease", leaseID, "--gateway", gwURL, "--token", execAgent), &upData); err != nil {
		t.Fatal(err)
	}

	// aru exec --lease L -- <argv0 占位> <数据占位> <secret 占位>
	out := runCLI(t, aruBin, "exec", "--lease", leaseID,
		"--secret-arg", "pw=hunter2",
		"--gateway", gwURL, "--token", execAgent, "--",
		"aru-file:"+upScript.FileID, "aru-file:"+upData.FileID, "aru-secret:pw")
	var callOut struct {
		Status string `json:"status"`
		Result struct {
			ExitCode int    `json:"exit_code"`
			Stdout   string `json:"stdout"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &callOut); err != nil {
		t.Fatal(err, string(out))
	}
	if callOut.Status != "SUCCEEDED" || callOut.Result.ExitCode != 0 {
		t.Fatalf("status=%s result=%s", callOut.Status, out)
	}
	// 脚本输出三行：标记、pwd（必须是租约目录）、cat 数据文件 + secret
	// 真值（printf 无换行，拼在第三行尾）。
	lines := strings.Split(strings.TrimSpace(callOut.Result.Stdout), "\n")
	leaseDir := filepath.Join(nodeDir, "leases", strings.SplitN(leaseID, ".", 2)[0])
	if len(lines) != 3 || lines[0] != "SCRIPT-RAN" || lines[1] != leaseDir || lines[2] != "PAYLOAD-CONTENT-42hunter2" {
		t.Fatalf("stdout mismatch: cwd=%q lines=%q want lease dir %q", leaseDir, lines, leaseDir)
	}

	// 反例 5：无 exec 能力的令牌调用执行命令被拒绝。
	out, err := captureCLI(t, aruBin, "exec", "--lease", leaseID, "--gateway", gwURL, "--token", noCapAgent, "--", "true")
	if err == nil || !bytes.Contains(out, []byte("CAPABILITY_DENIED")) {
		t.Fatalf("no-cap token exec: err=%v output=%s", err, out)
	}

	// evidence 导出：记录 + 产物字节一起打包，含这次调用、文件 SHA-256、
	// 上一租约状态与 Agent 自报。
	outDir := filepath.Join(t.TempDir(), "evidence")
	runCLI(t, aruBin, "evidence", leaseID, "--out", outDir, "--commit", "abc123", "--gateway", gwURL, "--token", execAgent)
	recRaw, err := os.ReadFile(filepath.Join(outDir, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Lease struct {
			ID string `json:"lease_id"`
		} `json:"lease"`
		Operations []struct {
			CallID string `json:"call_id"`
			Tool   string `json:"tool"`
			Status string `json:"status"`
			Params struct {
				Argv    []string          `json:"argv"`
				Secrets map[string]string `json:"secrets"`
			} `json:"params"`
		} `json:"operations"`
		Files []struct {
			FileID string `json:"file_id"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
		Previous map[string]struct {
			LeaseID       string `json:"lease_id"`
			EndedNormally *bool  `json:"ended_normally"`
		} `json:"previous_lease_ended_normally"`
		AgentReported map[string]string `json:"agent_reported"`
	}
	if err := json.Unmarshal(recRaw, &rec); err != nil {
		t.Fatal(err, string(recRaw))
	}
	if rec.Lease.ID != strings.SplitN(leaseID, ".", 2)[0] {
		t.Fatalf("evidence lease=%s want %s", rec.Lease.ID, leaseID)
	}
	foundExec := false
	for _, op := range rec.Operations {
		if op.Tool != "exec" {
			continue
		}
		foundExec = true
		if len(op.Params.Argv) == 0 {
			t.Fatalf("exec op missing argv: %+v", op)
		}
		// 审计 argv 明文保留占位符，secret 真值只存 HMAC。
		joined := strings.Join(op.Params.Argv, " ")
		if !strings.Contains(joined, "aru-secret:pw") {
			t.Fatalf("audit argv lost secret placeholder: %+v", op)
		}
		if strings.Contains(joined, "hunter2") {
			t.Fatalf("secret value leaked into audit argv: %+v", op)
		}
		if !strings.HasPrefix(op.Params.Secrets["pw"], "hmac:") {
			t.Fatalf("audit secret not hmac: %+v", op.Params.Secrets)
		}
	}
	if !foundExec {
		t.Fatalf("exec call missing from evidence operations: %s", recRaw)
	}
	foundHash := false
	for _, f := range rec.Files {
		if f.FileID == upData.FileID && f.SHA256 == upData.SHA256 {
			foundHash = true
		}
	}
	if !foundHash {
		t.Fatalf("uploaded file sha256 missing from evidence: %s", recRaw)
	}
	if _, ok := rec.Previous["desktop:agent-desktop"]; !ok {
		t.Fatalf("previous_lease_ended_normally missing desktop: %s", recRaw)
	}
	if rec.AgentReported["commit"] != "abc123" {
		t.Fatalf("agent-reported commit=%v", rec.AgentReported)
	}
	// 产物字节在包里：上传的数据文件按 file_id 落盘且哈希一致。
	dataPath := filepath.Join(outDir, "files", upData.FileID, "payload.txt")
	b, err := os.ReadFile(dataPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256Hex(b)
	if sum != upData.SHA256 || string(b) != "PAYLOAD-CONTENT-42" {
		t.Fatalf("artifact bytes sha=%s want %s", sum, upData.SHA256)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// captureCLI 与 runCLI 同，但保留输出与退出码供失败路径断言。
func captureCLI(t *testing.T, bin string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	out, err := cmd.CombinedOutput()
	return out, err
}

// aru call cancel 终止真实子进程：节点子进程把 PID 写进临时文件作为启动握手，
// 取消后只确认该 PID 消失。命令行同样含 sleep 424242 的无关进程不能冒充本次
// 子进程，取消也不得误杀它。waitCallRunning 入库屏障保留。
func TestE2ECallCancelTerminatesProcess(t *testing.T) {
	t.Parallel()
	gwURL, execAgent, _, _ := execE2EEnv(t)
	leaseID := acquireExecLease(t, gwURL, execAgent)

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("pid file should be absent before start: %v", err)
	}

	// 旧判据（ps 子串）会把这个无关进程当成「本次子进程已启动」。
	decoy := exec.Command("sleep", "424242")
	if err := decoy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = decoy.Process.Kill()
		_, _ = decoy.Process.Wait()
	})
	decoyPID := decoy.Process.Pid
	if !pidAlive(decoyPID) {
		t.Fatal("decoy not running")
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("new criterion matched decoy: %v", err)
	}

	done := make(chan []byte, 1)
	go func() {
		out, _ := captureCLI(t, aruBin, "exec", "--call-id", "c_cancel_e2e",
			"--lease", leaseID, "--gateway", gwURL, "--token", execAgent, "--",
			"sh", "-c", `printf %s "$$" > "$1.tmp" && mv "$1.tmp" "$1"; exec sleep 424242`, "sh", pidFile)
		done <- out
	}()
	childPID := waitPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
	if childPID == decoyPID {
		t.Fatalf("pid file is decoy %d", childPID)
	}
	if !pidAlive(childPID) {
		t.Fatalf("child pid %d not alive", childPID)
	}
	cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(childPID) + "/cmdline")
	if err != nil || !bytes.Contains(cmdline, []byte("424242")) {
		t.Fatalf("child pid %d identity cmdline=%q err=%v", childPID, cmdline, err)
	}
	waitCallRunning(t, gwURL, execAgent, "c_cancel_e2e")
	runCLI(t, aruBin, "call", "cancel", "--id", "c_cancel_e2e", "--lease", leaseID, "--gateway", gwURL, "--token", execAgent)
	out := <-done
	if !bytes.Contains(out, []byte("CANCELED")) {
		t.Fatalf("expected CANCELED, got %s", out)
	}
	waitPIDGone(t, childPID)
	if !pidAlive(decoyPID) {
		t.Fatal("decoy killed; cancel used marker match not exact pid")
	}
}

func waitCallRunning(t *testing.T, gw, token, callID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command(aruBin, "call", "result", "--id", callID, "--gateway", gw, "--token", token).CombinedOutput()
		if err != nil {
			if strings.Contains(string(out), "NOT_FOUND") {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			t.Fatalf("call_result lookup failed: %v: %s", err, out)
		}
		var result struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatal(err, string(out))
		}
		if result.Status == "RUNNING" {
			return
		}
		t.Fatalf("call %s reached %s before cancel", callID, result.Status)
	}
	t.Fatalf("call %s never became visible as RUNNING", callID)
}

func waitPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if n, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && n > 0 {
				return n
			}
		}
		<-tick.C
	}
	t.Fatalf("pid file %s never appeared", path)
	return 0
}

func waitPIDGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return
		}
		<-tick.C
	}
	t.Fatalf("pid %d survived cancel", pid)
}

func pidAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// stdout 超 1 MiB 的部分落溢出文件并回传：result 只带前 1 MiB，
// 总字节数可见。改坏 cappedWriter 或溢出回传会红。
func TestE2EExecStdoutOverflowArtifact(t *testing.T) {
	t.Parallel()
	gwURL, execAgent, _, _ := execE2EEnv(t)
	leaseID := acquireExecLease(t, gwURL, execAgent)

	total := (1 << 20) + 4096
	out := runCLI(t, aruBin, "exec", "--lease", leaseID, "--gateway", gwURL, "--token", execAgent, "--",
		"sh", "-c", "head -c $1 /dev/zero | tr '\\0' A", "sh", strconv.Itoa(total))
	var callOut struct {
		Status string `json:"status"`
		Result struct {
			StdoutBytes    int64  `json:"stdout_bytes"`
			Stdout         string `json:"stdout"`
			StdoutOverflow string `json:"stdout_overflow"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &callOut); err != nil {
		t.Fatal(err, string(out))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("status=%s out=%s", callOut.Status, out)
	}
	if callOut.Result.StdoutBytes != int64(total) || len(callOut.Result.Stdout) != 1<<20 {
		t.Fatalf("stdout bytes=%d inline=%d want total=%d inline=%d", callOut.Result.StdoutBytes, len(callOut.Result.Stdout), total, 1<<20)
	}
	if callOut.Result.StdoutOverflow == "" {
		t.Fatal("overflow artifact missing from result")
	}
}

// 证据包的 tar 结构契约：evidence.json 是第一个成员。改坏 evidence.go 的
// tar 布局会红。
func TestEvidenceTarLayout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr
	agent := mustAgentToken(t, gwURL, admin, "u1", "mac1:echo", "")
	devTok := mustDeviceToken(t, gwURL, admin, "mac1")

	// 租约授予要求资源由节点声明（#17）：连一个只带 echo 的节点（evidence 只看记录）。
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devTok, "--device", "mac1",
		"--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")

	// 无节点也能导出（只有租约记录的空证据）。
	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo", "--gateway", gwURL, "--token", agent)
	var l struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &l); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, gwURL+"/v1/leases/"+strings.SplitN(l.LeaseID, ".", 2)[0]+"/evidence", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+agent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("evidence status=%d body=%s", resp.StatusCode, raw)
	}
	tr := tar.NewReader(resp.Body)
	first := true
	sawEvidence := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if first {
			if hdr.Name != "evidence.json" {
				t.Fatalf("first tar member=%s want evidence.json", hdr.Name)
			}
			first = false
		}
		if hdr.Name == "evidence.json" {
			sawEvidence = true
		}
	}
	if !sawEvidence {
		t.Fatal("evidence.json missing from tar")
	}
}

// postExecCall 经真实 HTTP /v1/calls 下发 exec 调用（CLI 无参数增强通道，
// client/ 不在本卡范围），返回网关最终响应（同步等待调用结束）。
func postExecCall(t *testing.T, gwURL, token, leaseID string, params map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"call_id":  "c_enh_" + strings.ToLower(strconv.FormatInt(time.Now().UnixNano(), 36)),
		"lease_id": leaseID,
		"resource": "exec",
		"tool":     "exec",
		"params":   params,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, gwURL+"/v1/calls", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/calls status=%d body=%s", resp.StatusCode, out)
	}
	return out
}

// #313 行为验收 2：无桌面租约单独申请 exec 并真实执行成功（网关申请入口、
// 节点 authorize、调用全链路）。改坏任一层的桌面绑定回归都会红。
func TestE2EExecWithoutDesktopLease(t *testing.T) {
	t.Parallel()
	gwURL, execAgent, _, _ := execE2EEnv(t)
	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", "exec", "--gateway", gwURL, "--token", execAgent)
	var l struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &l); err != nil || l.LeaseID == "" {
		t.Fatalf("exec-only lease acquire: %v output=%s", err, raw)
	}
	out := runCLI(t, aruBin, "exec", "--lease", l.LeaseID, "--gateway", gwURL, "--token", execAgent, "--",
		"/bin/echo", "headless-ok")
	var call struct {
		Status string `json:"status"`
		Result struct {
			ExitCode int    `json:"exit_code"`
			Stdout   string `json:"stdout"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &call); err != nil || call.Status != "SUCCEEDED" ||
		call.Result.ExitCode != 0 || strings.TrimSpace(call.Result.Stdout) != "headless-ok" {
		t.Fatalf("exec on exec-only lease: status=%s result=%+v err=%v output=%s", call.Status, call.Result, err, out)
	}
}

// #313 行为验收 3（跨发布边界）：cwd/env(secret)/stdin(aru-file) 经真实
// 网关+节点+子进程全链路：上传文件字节逐字节抵达子进程标准输入、env 秘密
// 真值到达子进程、pwd 为指定目录；审计落库后 env 与 secrets 只有 HMAC、
// 秘密真值不以明文出现（evidence 从网关审计读出）。改坏参数接线、prepare
// 顺序或审计打码的任何一环都会红。
func TestE2EExecCwdEnvStdin(t *testing.T) {
	t.Parallel()
	gwURL, execAgent, _, _ := execE2EEnv(t)
	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", "exec", "--gateway", gwURL, "--token", execAgent)
	var l struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &l); err != nil || l.LeaseID == "" {
		t.Fatalf("exec-only lease acquire: %v output=%s", err, raw)
	}
	leaseID := l.LeaseID

	// 上传 stdin 数据文件。
	data := filepath.Join(t.TempDir(), "payload.txt")
	if err := os.WriteFile(data, []byte("STDIN-E2E-BYTES-42"), 0o600); err != nil {
		t.Fatal(err)
	}
	var up struct {
		FileID string `json:"file_id"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "file", "put", data, "--resource", "exec", "--lease", leaseID, "--gateway", gwURL, "--token", execAgent), &up); err != nil {
		t.Fatal(err)
	}

	cwd := t.TempDir()
	script := "cat; printf '\\n'; pwd; printf '%s\\n' \"$ARU_ENH_SECRET\""
	out := postExecCall(t, gwURL, execAgent, leaseID, map[string]any{
		"argv":    []string{"sh", "-c", script},
		"cwd":     cwd,
		"env":     map[string]any{"ARU_ENH_SECRET": "aru-secret:pw"},
		"stdin":   "aru-file:" + up.FileID,
		"secrets": map[string]any{"pw": "hunter2"},
	})
	var call struct {
		Status string `json:"status"`
		Result struct {
			ExitCode int    `json:"exit_code"`
			Stdout   string `json:"stdout"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &call); err != nil {
		t.Fatal(err, string(out))
	}
	if call.Status != "SUCCEEDED" || call.Result.ExitCode != 0 {
		t.Fatalf("enhanced exec call: status=%s output=%s", call.Status, out)
	}
	lines := strings.Split(strings.TrimSpace(call.Result.Stdout), "\n")
	if len(lines) != 3 || lines[0] != "STDIN-E2E-BYTES-42" || lines[1] != cwd || lines[2] != "hunter2" {
		t.Fatalf("stdout mismatch (stdin/cwd/env): %q want [%s %s hunter2]", call.Result.Stdout, "STDIN-E2E-BYTES-42", cwd)
	}

	// 审计落库经 evidence 导出验证：env 与 secrets 只有 HMAC，真值不落明文；
	// stdin 的 aru-file 引用保留（文件引用供取证恢复）。
	outDir := filepath.Join(t.TempDir(), "evidence")
	runCLI(t, aruBin, "evidence", leaseID, "--out", outDir, "--commit", "enh42", "--gateway", gwURL, "--token", execAgent)
	recRaw, err := os.ReadFile(filepath.Join(outDir, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(recRaw), "hunter2") {
		t.Fatalf("env secret value leaked into audit records: %s", recRaw)
	}
	var rec struct {
		Operations []struct {
			Tool   string `json:"tool"`
			Status string `json:"status"`
			Params struct {
				Env     string            `json:"env"`
				Secrets map[string]string `json:"secrets"`
				Stdin   string            `json:"stdin"`
			} `json:"params"`
		} `json:"operations"`
		AgentReported map[string]string `json:"agent_reported"`
	}
	if err := json.Unmarshal(recRaw, &rec); err != nil {
		t.Fatal(err, string(recRaw))
	}
	if rec.AgentReported["commit"] != "enh42" {
		t.Fatalf("wrong evidence export: %s", recRaw)
	}
	found := false
	for _, op := range rec.Operations {
		if op.Tool != "exec" || op.Status != "SUCCEEDED" || !strings.Contains(op.Params.Stdin, "aru-file:") {
			continue
		}
		found = true
		if !strings.HasPrefix(op.Params.Env, "hmac:") {
			t.Fatalf("audit env field not HMAC-masked as a unit: %s", recRaw)
		}
		if !strings.HasPrefix(op.Params.Secrets["pw"], "hmac:") {
			t.Fatalf("audit secrets not hmac: %+v", op.Params.Secrets)
		}
	}
	if !found {
		t.Fatalf("enhanced exec op missing from evidence: %s", recRaw)
	}
}
