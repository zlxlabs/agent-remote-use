package fs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 映射完成后、打开根句柄前，把父目录换成指向根外的符号链接。
// 改回按路径 os.Open/OpenFile 会读到或写出根外字节，本测试变红。
func TestPullPushRejectParentSymlinkSwapAfterMapping(t *testing.T) {
	const secret = "outside-secret-bytes"

	t.Run("pull", func(t *testing.T) {
		root, outside, parent := swapFixture(t, secret)
		leaseDir := t.TempDir()
		setOpenGate(t, func() { swapDirForSymlink(t, parent, outside) })
		_, err := invokeFS(t, "pull", fsdecl.PullParams{Path: filepath.Join(parent, "file.txt")}, leaseDir, "pull-swap", "", []string{root})
		if !proto.Is(err, FSRootEscape) {
			t.Fatalf("pull after parent swap error=%v, want %s", err, FSRootEscape)
		}
		assertTreeLacks(t, leaseDir, secret)
	})

	t.Run("push", func(t *testing.T) {
		root, outside, parent := swapFixture(t, secret)
		source := filepath.Join(t.TempDir(), "upload.bin")
		if err := os.WriteFile(source, []byte("pwned-payload"), 0o600); err != nil {
			t.Fatal(err)
		}
		setOpenGate(t, func() { swapDirForSymlink(t, parent, outside) })
		_, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: filepath.Join(parent, "out.bin")}, t.TempDir(), "push-swap", t.TempDir(), []string{root})
		if !proto.Is(err, FSRootEscape) {
			t.Fatalf("push after parent swap error=%v, want %s", err, FSRootEscape)
		}
		if _, err := os.Stat(filepath.Join(outside, "out.bin")); !os.IsNotExist(err) {
			t.Fatalf("push wrote outside root: stat err=%v", err)
		}
		outsideBytes, err := os.ReadFile(filepath.Join(outside, "file.txt"))
		if err != nil || string(outsideBytes) != secret {
			t.Fatalf("outside file changed: %q err=%v", outsideBytes, err)
		}
	})
}

func swapFixture(t *testing.T, secret string) (root, outside, parent string) {
	t.Helper()
	root, outside = t.TempDir(), t.TempDir()
	probe := filepath.Join(root, ".symlink-probe")
	if err := os.Symlink(outside, probe); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "file.txt"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	parent = filepath.Join(root, "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "file.txt"), []byte("inside-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, outside, parent
}

// 根内相对符号链接按 os.Root 跟随；绝对符号链接即使目标仍在根内也拒绝。
// 把绝对链接的打开改成先 EvalSymlinks 再按解析路径写，绝对链接用例会变红。
func TestInRootSymlinksUseOSRootRules(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "inside.txt")
	if err := os.WriteFile(inside, []byte("inside-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	relLink := filepath.Join(root, "rel-link")
	if err := os.Symlink("inside.txt", relLink); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	absLink := filepath.Join(root, "abs-link")
	if err := os.Symlink(inside, absLink); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(root, "rel-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sub, filepath.Join(root, "abs-dir")); err != nil {
		t.Fatal(err)
	}

	leaseDir := t.TempDir()
	raw, err := invokeFS(t, "pull", fsdecl.PullParams{Path: relLink}, leaseDir, "pull-rel", "", []string{root})
	pulled := invokeResult[fsdecl.PullResult](t, raw, err)
	got, err := os.ReadFile(pulled.File)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("inside-bytes")) || pulled.Name != "inside.txt" {
		t.Fatalf("relative symlink pull=%+v bytes=%q", pulled, got)
	}
	if _, err := invokeFS(t, "pull", fsdecl.PullParams{Path: absLink}, leaseDir, "pull-abs", "", []string{root}); !proto.Is(err, FSRootEscape) {
		t.Fatalf("absolute in-root symlink pull error=%v, want %s", err, FSRootEscape)
	}

	source := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(source, []byte("via-rel"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	raw, err = invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: filepath.Join(root, "rel-dir", "placed.bin")}, t.TempDir(), "push-rel", dataDir, []string{root})
	pushed := invokeResult[fsdecl.PushResult](t, raw, err)
	placed, err := os.ReadFile(filepath.Join(sub, "placed.bin"))
	if err != nil || string(placed) != "via-rel" || pushed.Path != filepath.Join(sub, "placed.bin") {
		t.Fatalf("relative dir symlink push=%+v bytes=%q err=%v", pushed, placed, err)
	}
	if _, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: filepath.Join(root, "abs-dir", "placed.bin")}, t.TempDir(), "push-abs", dataDir, []string{root}); !proto.Is(err, FSRootEscape) {
		t.Fatalf("absolute dir symlink push error=%v, want %s", err, FSRootEscape)
	}
	if _, err := os.Stat(filepath.Join(sub, "placed.bin")); err != nil || string(mustRead(t, filepath.Join(sub, "placed.bin"))) != "via-rel" {
		t.Fatalf("absolute symlink push changed the inside file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "abs-dir", "nope.bin")); !os.IsNotExist(err) {
		t.Fatal("absolute symlink push created a file through the link")
	}

	listRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Glob: "*-link"}, t.TempDir(), "list-links", "", []string{root})
	listed := invokeResult[fsdecl.ListResult](t, listRaw, err)
	if len(listed.Entries) != 2 {
		t.Fatalf("in-root symlinks must stay listable without following: %+v", listed)
	}
	for _, entry := range listed.Entries {
		if entry.Type != "symlink" || entry.ResolvedPath != inside {
			t.Fatalf("symlink entry=%+v", entry)
		}
	}
	if _, err := invokeFS(t, "list", fsdecl.ListParams{Path: filepath.Join(root, "abs-dir")}, t.TempDir(), "list-abs-dir", "", []string{root}); !proto.Is(err, FSRootEscape) {
		t.Fatalf("list through absolute directory symlink error=%v, want %s", err, FSRootEscape)
	}
	relListRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: filepath.Join(root, "rel-dir")}, t.TempDir(), "list-rel-dir", "", []string{root})
	relListed := invokeResult[fsdecl.ListResult](t, relListRaw, err)
	if len(relListed.Entries) != 1 || relListed.Entries[0].Name != "placed.bin" {
		t.Fatalf("list through relative directory symlink=%+v", relListed)
	}
}

func setOpenGate(t *testing.T, fn func()) {
	t.Helper()
	fsOpenGate = fn
	t.Cleanup(func() { fsOpenGate = nil })
}

func swapDirForSymlink(t *testing.T, dir, target string) {
	t.Helper()
	if _, err := os.Lstat(dir + ".real"); err == nil {
		return
	}
	if err := os.Rename(dir, dir+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
}

func assertTreeLacks(t *testing.T, root, secret string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("secret leaked to %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
