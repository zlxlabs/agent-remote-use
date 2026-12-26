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
	"testing"
)

// fsE2EEnv 拉起真实网关与节点（--allow-fs --fs-root）并建好令牌：
// fsAgent 带 fs 能力，noCapAgent 不带。
type fsE2EEnv struct {
	gwURL      string
	fsAgent    string
	noCapAgent string
	admin      string
	fsRoot     string
}

func startFsE2EEnv(t *testing.T) fsE2EEnv {
	t.Helper()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	fsRoot := t.TempDir()
	fsAgent := mustAgentToken(t, gwURL, admin, "u1", "mac1:fs,mac1:echo", "fs")
	noCapAgent := mustAgentToken(t, gwURL, admin, "u1", "mac1:fs,mac1:echo", "")
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", mustDeviceToken(t, gwURL, admin, "mac1"),
		"--device", "mac1", "--data-dir", nodeDir,
		"--allow-fs", "--fs-root", fsRoot, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	return fsE2EEnv{gwURL: gwURL, fsAgent: fsAgent, noCapAgent: noCapAgent, admin: admin, fsRoot: fsRoot}
}

func acquireFsLease(t *testing.T, env fsE2EEnv, holder string) string {
	t.Helper()
	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", holder, "--device", "mac1",
		"--resource", "fs", "--gateway", env.gwURL, "--token", env.fsAgent)
	var out struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.LeaseID == "" {
		t.Fatalf("fs lease: %v %s", err, raw)
	}
	return out.LeaseID
}

// 端到端主链路：双 Agent 租约并发持有 fs 互不阻塞；fs pull 把含非 UTF-8
// 字节的二进制经网关无损拉回并逐字节一致；fs push 新建、默认 fail 拒绝覆盖、
// 带 expected_version 的 replace 成功替换。改坏节点接线、CLI 编排、伴随资源
// 互斥或版本冲突透传的任何一环都会红。
func TestE2EFsCompanionPullPush(t *testing.T) {
	t.Parallel()
	env := startFsE2EEnv(t)

	// 双 Agent 租约并发持有：echo 租约在前，fs 租约随后，两者都成功
	// （fs 是伴随资源，不参与设备级互斥）。
	echoRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "agent-a", "--device", "mac1",
		"--resource", "echo", "--gateway", env.gwURL, "--token", env.fsAgent)
	var echoLease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(echoRaw, &echoLease); err != nil || echoLease.LeaseID == "" {
		t.Fatalf("echo lease: %v %s", err, echoRaw)
	}
	fsLease := acquireFsLease(t, env, "agent-b")

	// 远端二进制（非 UTF-8 字节）经 fs pull 无损拉回。
	content := make([]byte, 512*1024)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(env.fsRoot, "binary.bin")
	if err := os.WriteFile(remote, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	pulled := filepath.Join(t.TempDir(), "binary.bin")
	pullRaw := runCLI(t, aruBin, "fs", "pull", remote,
		"--out", pulled, "--lease", fsLease, "--gateway", env.gwURL, "--token", env.fsAgent)
	var pullOut struct {
		FileID        string `json:"file_id"`
		Name          string `json:"name"`
		Size          int64  `json:"size"`
		SHA256        string `json:"sha256"`
		SourceChanged bool   `json:"source_changed"`
		Out           string `json:"out"`
	}
	if err := json.Unmarshal(pullRaw, &pullOut); err != nil {
		t.Fatal(err, string(pullRaw))
	}
	if pullOut.FileID == "" || pullOut.Name != "binary.bin" || pullOut.Size != int64(len(content)) ||
		pullOut.SHA256 != hex.EncodeToString(sum[:]) || pullOut.SourceChanged || pullOut.Out != pulled {
		t.Fatalf("pull output=%s", pullRaw)
	}
	got, err := os.ReadFile(pulled)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("pulled bytes differ: got %d bytes", len(got))
	}

	// fs push 新建：写入远端新路径并返回版本。
	local := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(local, []byte("first-version"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(env.fsRoot, "report.txt")
	pushRaw := runCLI(t, aruBin, "fs", "push", local,
		"--dest", dest, "--lease", fsLease, "--gateway", env.gwURL, "--token", env.fsAgent)
	var pushOut struct {
		FileID  string `json:"file_id"`
		Path    string `json:"path"`
		Size    int64  `json:"size"`
		SHA256  string `json:"sha256"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(pushRaw, &pushOut); err != nil {
		t.Fatal(err, string(pushRaw))
	}
	if pushOut.Path != dest || pushOut.Size != int64(len("first-version")) || pushOut.Version == "" {
		t.Fatalf("push output=%s", pushRaw)
	}
	placed, err := os.ReadFile(dest)
	if err != nil || string(placed) != "first-version" {
		t.Fatalf("remote bytes err=%v got=%q", err, placed)
	}

	// 默认 if_exists=fail：同目标再 push 被拒（CONFLICT 原样透传），
	// 远端内容不变。
	conflict := runExpectFail(t, aruBin, "fs", "push", local,
		"--dest", dest, "--lease", fsLease, "--gateway", env.gwURL, "--token", env.fsAgent)
	if !bytes.Contains(conflict, []byte("CONFLICT")) {
		t.Fatalf("default if_exists=fail want CONFLICT, got %s", conflict)
	}
	if kept, e := os.ReadFile(dest); e != nil || string(kept) != "first-version" {
		t.Fatalf("rejected push must not touch the target: %q %v", kept, e)
	}

	// 带 expected_version 的 replace：替换成功，远端内容更新，版本变化。
	second := filepath.Join(t.TempDir(), "second.txt")
	if err := os.WriteFile(second, []byte("second-version-longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	replaceRaw := runCLI(t, aruBin, "fs", "push", second,
		"--dest", dest, "--lease", fsLease, "--if-exists", "replace",
		"--expected-version", pushOut.Version, "--gateway", env.gwURL, "--token", env.fsAgent)
	var replaceOut struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(replaceRaw, &replaceOut); err != nil || replaceOut.Version == "" {
		t.Fatal(err, string(replaceRaw))
	}
	if replaceOut.Version == pushOut.Version {
		t.Fatalf("replace must produce a new version: %s", replaceRaw)
	}
	if replaced, e := os.ReadFile(dest); e != nil || string(replaced) != "second-version-longer" {
		t.Fatalf("replaced bytes err=%v got=%q", e, replaced)
	}

	// fs pull 对根目录之外的路径拒绝（--fs-root 限制），远端文件不被读走。
	outside := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := runExpectFail(t, aruBin, "fs", "pull", outside,
		"--out", filepath.Join(t.TempDir(), "stolen.bin"), "--lease", fsLease,
		"--gateway", env.gwURL, "--token", env.fsAgent)
	if !bytes.Contains(blocked, []byte("outside allowed roots")) {
		t.Fatalf("pull outside roots want rejection, got %s", blocked)
	}

	_ = runCLI(t, aruBin, "lease", "release", "--lease", fsLease, "--gateway", env.gwURL, "--token", env.fsAgent)
	_ = runCLI(t, aruBin, "lease", "release", "--lease", echoLease.LeaseID, "--gateway", env.gwURL, "--token", env.fsAgent)
}

// 令牌无 fs 能力时调用被拒（CAPABILITY_DENIED，网关能力闸）；节点未开
// --allow-fs 时 fs 资源根本不上报，租约申请拿不到 fs 资源（NO_MATCH）。
// 改坏能力闸或未启用时的资源上报会红。
func TestE2EFsCapabilityDeniedAndNodeOptIn(t *testing.T) {
	t.Parallel()
	env := startFsE2EEnv(t)
	fsLease := acquireFsLease(t, env, "cap-check")
	remote := filepath.Join(env.fsRoot, "allowed.txt")
	if err := os.WriteFile(remote, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 无 fs 能力的令牌：调用在网关被拒，不产生节点调用行。
	denied := runExpectFail(t, aruBin, "fs", "pull", remote,
		"--out", filepath.Join(t.TempDir(), "no.bin"), "--lease", fsLease,
		"--gateway", env.gwURL, "--token", env.noCapAgent)
	if !bytes.Contains(denied, []byte("CAPABILITY_DENIED")) {
		t.Fatalf("want CAPABILITY_DENIED, got %s", denied)
	}

	// 节点未开 --allow-fs：fs 资源不上报，租约申请无匹配资源（用含 mac2
	// 白名单的令牌排除授权拦截，直接命中资源申报谓词）。
	mac2Agent := mustAgentToken(t, env.gwURL, env.admin, "u2", "mac2:fs", "fs")
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", env.gwURL, "--token", mustDeviceToken(t, env.gwURL, env.admin, "mac2"),
		"--device", "mac2", "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, env.gwURL, env.admin, "mac2", "online")
	off := runExpectFail(t, aruBin, "lease", "acquire", "--holder", "optin", "--device", "mac2",
		"--resource", "fs", "--gateway", env.gwURL, "--token", mac2Agent)
	if bytes.Contains(off, []byte(`"lease"`)) {
		t.Fatalf("fs must not be grantable on a node without --allow-fs: %s", off)
	}
	if !bytes.Contains(off, []byte("DEVICE_UNAVAILABLE")) || !bytes.Contains(off, []byte("does not provide resource fs")) {
		t.Fatalf("want DEVICE_UNAVAILABLE for unoffered fs, got %s", off)
	}
}
