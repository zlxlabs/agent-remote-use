package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestE2EFileChannel 走真实 CLI 全链路：上传、占位符换路径、上游读文件产产物、
// 取回产物 SHA-256 一致；传输期间设备保持 online（反例 23）；
// 字面路径与跨 User 读取被拒。
func TestE2EFileChannel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))

	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1", "--resources", "mac1:echo,mac1:browser:webbridge:work", "--gateway", gwURL, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil {
		t.Fatal(err, string(devRaw))
	}

	nodeDir := t.TempDir()
	writeWebbridgeProfiles(t, nodeDir, "work")
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo", "--browser", "webbridge:work", "--gateway", gwURL, "--token", agentOut.Token)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}

	missingResourcePath := filepath.Join(t.TempDir(), "no-resource.bin")
	if err := os.WriteFile(missingResourcePath, []byte("resource required"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingResource := runExpectFail(t, aruBin, "file", "put", missingResourcePath,
		"--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	if !bytes.Contains(missingResource, []byte("BAD_REQUEST")) {
		t.Fatalf("multi-resource file put without --resource: want BAD_REQUEST, got %s", missingResource)
	}

	// 64MB 随机内容：上传、下载、产物三条流都走 HTTP，不占 WS；
	// 传输窗口拉长让在线轮询必然命中（反例 23）
	content := make([]byte, 64<<20)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "app.bin")
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)

	putRaw := runCLI(t, aruBin, "file", "put", src, "--lease", leaseOut.LeaseID, "--resource", "echo", "--gateway", gwURL, "--token", agentOut.Token)
	var put struct {
		FileID string `json:"file_id"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	if err := json.Unmarshal(putRaw, &put); err != nil {
		t.Fatal(err, string(putRaw))
	}
	if put.FileID == "" || put.SHA256 != hex.EncodeToString(sum[:]) || put.Size != int64(len(content)) {
		t.Fatalf("put=%s", putRaw)
	}

	// 调用期间并发确认设备保持 online（反例 23）
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var onlineSeen bool
	var mu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				out, err := exec.Command(aruBin, "status", "--gateway", gwURL, "--token", admin).CombinedOutput()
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
					if d.Name == "mac1" && d.Status == "online" {
						mu.Lock()
						onlineSeen = true
						mu.Unlock()
					}
				}
			}
		}
	}()

	params := `{"path":"aru-file:` + put.FileID + `","out_path":""}`
	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", params, "--call-id", "c_file_e2e",
		"--gateway", gwURL, "--token", agentOut.Token)
	close(stop)
	wg.Wait()
	mu.Lock()
	seen := onlineSeen
	mu.Unlock()
	if !seen {
		t.Fatal("device never reported online during file transfer (counter-example 23)")
	}

	var callOut struct {
		Status string          `json:"status"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("status=%s error=%s body=%s", callOut.Status, callOut.Error, callRaw)
	}
	var result struct {
		Params struct {
			Path    string `json:"path"`
			OutPath string `json:"out_path"`
		} `json:"params"`
		OutPath string `json:"out_path"`
	}
	if err := json.Unmarshal(callOut.Result, &result); err != nil {
		t.Fatal(err, string(callOut.Result))
	}
	// 上游读到的是节点租约目录内的绝对路径（跨边界断言）
	if !filepath.IsAbs(result.Params.Path) || !strings.Contains(result.Params.Path, filepath.Join("leases", strings.SplitN(leaseOut.LeaseID, ".", 2)[0], "files", put.FileID)) {
		t.Fatalf("upstream path=%s", result.Params.Path)
	}
	// 返回值里的路径已换成文件 ID
	if result.OutPath == "" || strings.HasPrefix(result.OutPath, "/") {
		t.Fatalf("result out_path=%s", result.OutPath)
	}

	// 取回产物，SHA-256 一致
	dst := filepath.Join(t.TempDir(), "out.bin")
	getRaw := runCLI(t, aruBin, "file", "get", result.OutPath, "--out", dst, "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	var get struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(getRaw, &get); err != nil {
		t.Fatal(err, string(getRaw))
	}
	back, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(back) != sum {
		t.Fatalf("round trip sha mismatch: %x", sha256.Sum256(back))
	}
	if get.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("get=%s", getRaw)
	}

	// 反例 3/10：字面路径调用被拒，不产生产物
	bad := runExpectFail(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"path":"`+src+`","out_path":""}`, "--call-id", "c_literal",
		"--gateway", gwURL, "--token", agentOut.Token)
	if !bytes.Contains(bad, []byte("INVALID_FILE_REF")) {
		t.Fatalf("literal path: want INVALID_FILE_REF, got %s", bad)
	}

	// 跨 User 读取被拒
	u2Raw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u2", "--resources", "mac1:echo", "--gateway", gwURL, "--token", admin)
	var u2Out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(u2Raw, &u2Out); err != nil {
		t.Fatal(err)
	}
	u2dst := filepath.Join(t.TempDir(), "steal.bin")
	out2 := runExpectFail(t, aruBin, "file", "get", put.FileID, "--out", u2dst, "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", u2Out.Token)
	if !bytes.Contains(out2, []byte("UNAUTHORIZED")) {
		t.Fatalf("cross user: want UNAUTHORIZED, got %s", out2)
	}

	_ = runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
}

func runExpectFail(t *testing.T, bin string, args ...string) []byte {
	t.Helper()
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err == nil {
		t.Fatalf("%s %s: expected failure, got success: %s", bin, strings.Join(args, " "), out)
	}
	return out
}

// file get 的原子落盘（PR #8 收口）：先写同目录临时文件、校验通过再 rename，
// 任何失败只删临时文件，绝不删 --out 原有文件；--out 是目录时明确报错。
// 改坏 client/ops_file.go 的落盘顺序（直接 Create --out、失败删 --out）会红。
func TestE2EFileGetPreservesOutOnFailure(t *testing.T) {
	t.Parallel()
	gwDir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", gwDir)))
	gwURL := startGatewayProc(t, gwDir)
	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil {
		t.Fatal(err, string(devOut.Token))
	}
	stopNode, _ := startNodeProc(t, gwURL, devOut.Token, "mac1", t.TempDir())
	defer stopNode()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo", "--gateway", gwURL, "--token", agentOut.Token)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}

	content := []byte("artifact-payload")
	src := filepath.Join(t.TempDir(), "artifact.bin")
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	putRaw := runCLI(t, aruBin, "file", "put", src, "--lease", leaseOut.LeaseID, "--resource", "echo", "--gateway", gwURL, "--token", agentOut.Token)
	var put struct {
		FileID string `json:"file_id"`
	}
	if err := json.Unmarshal(putRaw, &put); err != nil {
		t.Fatal(err, string(putRaw))
	}

	// --out 已有文件：下载失败（网关侧内容被改 → 哈希不符）不得动它。
	outDir := t.TempDir()
	out := filepath.Join(outDir, "keep.bin")
	if err := os.WriteFile(out, []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	gwFile := filepath.Join(gwDir, "files", put.FileID)
	if err := os.WriteFile(gwFile, []byte("tampered-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	failed := runExpectFail(t, aruBin, "file", "get", put.FileID, "--out", out, "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	if !bytes.Contains(failed, []byte("FILE_HASH_MISMATCH")) {
		t.Fatalf("tampered download want FILE_HASH_MISMATCH, got %s", failed)
	}
	kept, readErr := os.ReadFile(out)
	if readErr != nil || string(kept) != "sentinel" {
		t.Fatalf("failed download must not touch the existing --out file, want sentinel got %q (err=%v)", kept, readErr)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "keep.bin" {
			t.Fatalf("failed download must clean its temp file, leftover %s", e.Name())
		}
	}

	// 内容还原后下载成功，--out 被替换为下载内容。
	if err := os.WriteFile(gwFile, content, 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, aruBin, "file", "get", put.FileID, "--out", out, "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("download content mismatch: got %q", got)
	}

	// --out 是目录：明确报错，不在目录里落文件。
	dirOut := filepath.Join(outDir, "as-dir")
	if err := os.MkdirAll(dirOut, 0o700); err != nil {
		t.Fatal(err)
	}
	failed = runExpectFail(t, aruBin, "file", "get", put.FileID, "--out", dirOut, "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	if !bytes.Contains(failed, []byte("is a directory")) {
		t.Fatalf("--out directory want explicit error, got %s", failed)
	}
}
