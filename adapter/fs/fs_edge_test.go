package fs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func setPushPublishedGate(t *testing.T, fn func()) {
	t.Helper()
	fsPushPublishedGate = fn
	t.Cleanup(func() { fsPushPublishedGate = nil })
}

// canonicalTempDir 返回已解析符号链接的临时目录：TMPDIR 经符号链接时（如 macOS 的
// /var -> /private/var），适配器返回规范化路径，测试侧路径必须先规范化才能比较。
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// 根外与悬空符号链接只按条目本体列出，不让合法目录的 list 整表失败，
// 也不解引用越界读取目标元数据。
// 改回「逐条 bindPath 失败即 return」时，本测试在 list 报错处变红。
func TestFSListListsDanglingAndEscapingSymlinksAsEntries(t *testing.T) {
	root, outside := canonicalTempDir(t), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "missing.txt"), dangling); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	escaping := filepath.Join(root, "escape")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), escaping); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []struct{ name, dataDir string }{
		{"no-data-dir", ""},
		{"with-data-dir", t.TempDir()},
	} {
		t.Run(mode.name, func(t *testing.T) {
			raw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root}, t.TempDir(), "list-"+mode.name, mode.dataDir, []string{root})
			listed := invokeResult[fsdecl.ListResult](t, raw, err)
			var wire struct {
				Entries []map[string]json.RawMessage `json:"entries"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				t.Fatal(err)
			}
			if len(listed.Entries) != 3 {
				t.Fatalf("entries=%+v; want dangling, escape and ok.txt", listed.Entries)
			}
			for i, want := range []struct{ name, path, kind string }{
				{"dangling", dangling, "symlink"},
				{"escape", escaping, "symlink"},
				{"ok.txt", filepath.Join(root, "ok.txt"), "file"},
			} {
				entry := listed.Entries[i]
				if entry.Name != want.name || entry.Type != want.kind || entry.ResolvedPath != want.path {
					t.Fatalf("entry %d = %+v; want name=%s type=%s resolved_path=%s", i, entry, want.name, want.kind, want.path)
				}
				if _, ok := wire.Entries[i]["version"]; ok {
					t.Fatalf("entry %d contains version: %s", i, raw)
				}
			}
		})
	}

	// 读边界不放松：同一批链接走 stat 仍然被拒，只有 list 降级为条目本体。
	for _, path := range []string{dangling, escaping} {
		if _, err := invokeFS(t, "stat", fsdecl.StatParams{Path: path}, t.TempDir(), "stat-link", "", []string{root}); err == nil {
			t.Fatalf("stat %s accepted an unresolvable symlink", path)
		}
	}
}

// 指向 DataDir 的符号链接仍按 DataDir 拒绝整表失败，list 的降级不放宽该边界。
// 删掉 listUnboundLink 里的 DataDir 复核时，本测试在「期望拒绝却拿到结果」处变红。
func TestFSListKeepsDataDirSymlinkDenied(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "node.token"), []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data/node.token", filepath.Join(root, "alias")); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	out, err := invokeFS(t, "list", fsdecl.ListParams{Path: root}, t.TempDir(), "list-data-link", dataDir, []string{root})
	if err == nil || !strings.Contains(err.Error(), "DataDir") || out != nil {
		t.Fatalf("list result=%s err=%v; want DataDir denial", out, err)
	}
}

// push 被强杀后遗留的暂存名不是用户产物，默认通配符不能把它当候选。
// 删掉 fs_wait.go 的 isPushTempName 过滤时，本测试在候选多出 .aru-fs-push-* 处变红。
func TestFSWaitSkipsLeftoverPushStagingNames(t *testing.T) {
	directory := t.TempDir()
	payload := filepath.Join(directory, "payload.txt")
	if err := os.WriteFile(payload, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(directory, pushTempPrefix+"0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(leftover, []byte("staged"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, StableMS: 5, TimeoutSeconds: 2}, t.TempDir(), "wait-temp", "", []string{directory})
	result := invokeResult[fsdecl.WaitResult](t, raw, err)
	if len(result.Candidates) != 1 || result.Candidates[0].Name != "payload.txt" {
		t.Fatalf("wait candidates=%+v; want only payload.txt", result.Candidates)
	}
}

// 硬链接发布成功后移除临时名失败，只能留诊断日志，不能把结果改写成失败：
// 否则节点报 FAILED/INTERNAL 而目标已经发布，状态与磁盘不一致。
// 删掉 stagePush 的 published 分支时，本测试在 push 返回 FS_ROOT_ESCAPE 处变红。
func TestFSPushKeepsSuccessWhenTempCleanupFailsAfterPublish(t *testing.T) {
	const payload = "published-payload"
	root := canonicalTempDir(t)
	dir := filepath.Join(root, "dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(source, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	oldOutput := log.Writer()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldOutput) })
	// 发布成功后把目标目录换成指向根外的符号链接：随后移除临时名会以 root escape 失败。
	setPushPublishedGate(t, func() { swapDirForSymlink(t, dir, outside) })

	raw, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: filepath.Join(dir, "out.bin")}, t.TempDir(), "push-cleanup", t.TempDir(), []string{root})
	pushed := invokeResult[fsdecl.PushResult](t, raw, err)
	if pushed.Path != filepath.Join(dir, "out.bin") || pushed.Size != int64(len(payload)) {
		t.Fatalf("push result=%+v", pushed)
	}
	if got := mustRead(t, filepath.Join(dir+".real", "out.bin")); got != payload {
		t.Fatalf("published bytes=%q, want %q", got, payload)
	}
	if !strings.Contains(logs.String(), "temporary name cleanup failed") {
		t.Fatalf("cleanup failure was not reported as a diagnostic: %q", logs.String())
	}
	entries, err := os.ReadDir(dir + ".real")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries after failed cleanup=%v; want the target and the leftover staging name", entries)
	}
	for _, entry := range entries {
		if entry.Name() != "out.bin" && !isPushTempName(entry.Name()) {
			t.Fatalf("unexpected entry %q", entry.Name())
		}
	}
}

// DataDir 判定用已检查的父句柄取到目标身份；判定之后同名路径被换成 DataDir 文件的硬链接，
// 后续 open/stat/lstat 必须按身份不符拒绝，而不是读到 DataDir 字节。
// 删掉 checkReadIdentity 时三条断言全部变红。
func TestCheckReadIdentityRejectsSwapAfterDataDirCheck(t *testing.T) {
	root, dataDir := t.TempDir(), t.TempDir()
	secret := filepath.Join(dataDir, "node.token")
	if err := os.WriteFile(secret, []byte("secret-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte("public"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := &fsdecl.Internal{LeaseDir: t.TempDir(), LeaseID: "lease", DispatchID: "read-identity", DataDir: dataDir, Roots: []string{root}}
	bound, err := bindReadPath(victim, in)
	if err != nil {
		t.Fatal(err)
	}
	defer bound.Close()
	// 判定之后把同名路径换成 DataDir 文件的硬链接：路径没变，文件身份变了。
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, victim); err != nil {
		t.Skipf("hard links not available in this test environment: %v", err)
	}
	if _, err := bound.open(); !proto.Is(err, proto.FS_ROOT_ESCAPE) {
		t.Fatalf("open after identity swap error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
	}
	if _, err := bound.stat(); !proto.Is(err, proto.FS_ROOT_ESCAPE) {
		t.Fatalf("stat after identity swap error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
	}
	if _, err := bound.lstat(); !proto.Is(err, proto.FS_ROOT_ESCAPE) {
		t.Fatalf("lstat after identity swap error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
	}
}

// cancelAfterReads 前 allowed 次 Err() 返回 nil，之后返回 context.Canceled，
// 让 io.Copy 的读循环在复制中途确定性地停下，不依赖 sleep 或文件大小猜测。
type cancelAfterReads struct {
	context.Context
	allowed int
	reads   int
}

func (c *cancelAfterReads) Err() error {
	if c.reads >= c.allowed {
		return context.Canceled
	}
	c.reads++
	return nil
}

// 读到一半取消：已经开始的快照复制必须停下、丢弃半成品，不返回结果。
// 把 pull 复制换成不检查 context 的 io.Copy 时，本测试在「复制完整成功」处变红。
func TestFSPullCancelMidCopyDiscardsSnapshot(t *testing.T) {
	root, leaseDir := t.TempDir(), t.TempDir()
	source := filepath.Join(root, "big.bin")
	payload := bytes.Repeat([]byte("0123456789abcdef"), (512<<10)/16)
	if err := os.WriteFile(source, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	params, err := json.Marshal(fsdecl.PullParams{Path: source})
	if err != nil {
		t.Fatal(err)
	}
	in, err := json.Marshal(fsdecl.Internal{Params: params, LeaseDir: leaseDir, LeaseID: "lease", DispatchID: "pull-mid", Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := &cancelAfterReads{Context: t.Context(), allowed: 2}
	result, err := (&Adapter{}).InvokeContext(ctx, "pull", in, nil)
	if !errors.Is(err, context.Canceled) || len(result) != 0 {
		t.Fatalf("pull result=%s err=%v; want mid-copy cancellation with no result", result, err)
	}
	if ctx.reads != ctx.allowed {
		t.Fatalf("copy stopped after %d reads, want %d reads before cancellation", ctx.reads, ctx.allowed)
	}
	if _, err := os.Stat(filepath.Join(leaseDir, "out", "pull-mid", "file")); !os.IsNotExist(err) {
		t.Fatalf("canceled pull kept the partial snapshot: %v", err)
	}
	if got := mustRead(t, source); got != string(payload) {
		t.Fatalf("canceled pull changed the source: %d bytes", len(got))
	}
}
