package fs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
		if !proto.Is(err, proto.FS_ROOT_ESCAPE) {
			t.Fatalf("pull after parent swap error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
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
		if !proto.Is(err, proto.FS_ROOT_ESCAPE) {
			t.Fatalf("push after parent swap error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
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
	if _, err := invokeFS(t, "pull", fsdecl.PullParams{Path: absLink}, leaseDir, "pull-abs", "", []string{root}); !proto.Is(err, proto.FS_ROOT_ESCAPE) {
		t.Fatalf("absolute in-root symlink pull error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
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
	if _, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: filepath.Join(root, "abs-dir", "placed.bin")}, t.TempDir(), "push-abs", dataDir, []string{root}); !proto.Is(err, proto.FS_ROOT_ESCAPE) {
		t.Fatalf("absolute dir symlink push error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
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
	if _, err := invokeFS(t, "list", fsdecl.ListParams{Path: filepath.Join(root, "abs-dir")}, t.TempDir(), "list-abs-dir", "", []string{root}); !proto.Is(err, proto.FS_ROOT_ESCAPE) {
		t.Fatalf("list through absolute directory symlink error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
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

func setPushGate(t *testing.T, fn func()) {
	t.Helper()
	fsPushGate = fn
	t.Cleanup(func() { fsPushGate = nil })
}

func setPushPinnedGate(t *testing.T, fn func()) {
	t.Helper()
	fsPushPinnedGate = fn
	t.Cleanup(func() { fsPushPinnedGate = nil })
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

// 配置根在 Lstat 之后、OpenRoot 之前被换成根外目录时，句柄不能钉在根外。
// 删掉 bindPath 里的 os.SameFile 比对会读到根外字节，本测试变红。
func TestOpenRootRejectsReplacedRootDirectory(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	const secret = "root-swap-secret"
	if err := os.WriteFile(filepath.Join(outside, "file.txt"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, ".probe")); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	leaseDir := t.TempDir()
	setOpenGate(t, func() { swapDirForSymlink(t, root, outside) })
	_, err := invokeFS(t, "pull", fsdecl.PullParams{Path: filepath.Join(root, "file.txt")}, leaseDir, "pull-root-swap", "", []string{root})
	if !proto.Is(err, proto.FS_ROOT_ESCAPE) {
		t.Fatalf("replaced root error=%v, want %s", err, proto.FS_ROOT_ESCAPE)
	}
	assertTreeLacks(t, leaseDir, secret)
	if got, err := os.ReadFile(filepath.Join(outside, "file.txt")); err != nil || string(got) != secret {
		t.Fatalf("outside file changed: %q err=%v", got, err)
	}
}

// 映射后把根内父目录换成指向 DataDir 的相对链接，push 不能把字节写进 DataDir。
// 删掉 guardDataDir 的解析拒绝、只留映射时的字符串比较，本测试会在 DataDir 里看到文件。
func TestPushRejectsParentSwappedToDataDir(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "aru-data")
	nested := filepath.Join(dataDir, "nested")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(source, []byte("pwned-into-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("aru-data", filepath.Join(root, ".probe")); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	os.Remove(filepath.Join(root, ".probe"))
	kept := filepath.Join(root, "kept")
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: filepath.Join(kept, "ok.bin")}, t.TempDir(), "push-data-ok", dataDir, []string{root})
	invokeResult[fsdecl.PushResult](t, raw, err)
	if got := mustRead(t, filepath.Join(kept, "ok.bin")); got != "pwned-into-data" {
		t.Fatalf("legitimate push inside root but outside DataDir wrote %q", got)
	}
	cases := []struct {
		name string
		link string
		out  string
	}{
		{name: "data dir", link: "aru-data", out: filepath.Join(dataDir, "out.bin")},
		{name: "nested", link: "aru-data/nested", out: filepath.Join(nested, "out.bin")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := filepath.Join(root, "parent-"+strings.ReplaceAll(tc.name, " ", "-"))
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			setOpenGate(t, func() { swapDirForSymlink(t, parent, tc.link) })
			_, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: filepath.Join(parent, "out.bin")}, t.TempDir(), "push-data-swap", dataDir, []string{root})
			if err == nil || !strings.Contains(err.Error(), "DataDir") {
				t.Fatalf("push error=%v, want DataDir rejection", err)
			}
			if _, err := os.Stat(tc.out); !os.IsNotExist(err) {
				t.Fatalf("push wrote into DataDir: %v", err)
			}
		})
	}
}

// 父句柄判定通过后、创建文件前，把父目录换成指向 DataDir 的相对链接。
// 删掉第二次 judgeParent，改为沿用第一次句柄直接写入时 push 成功，本测试变红。
// 改回按原相对路径 openFile/rename 时，DataDir 里会出现新文件，本测试变红。
func TestPushRejectsDataDirSwapAfterParentJudgment(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "aru-data")
	nested := filepath.Join(dataDir, "nested")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(source, []byte("late-swap"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("aru-data", filepath.Join(root, ".probe")); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	os.Remove(filepath.Join(root, ".probe"))
	cases := []struct {
		name string
		link string
		mode string
	}{
		{name: "fail", link: "aru-data", mode: "fail"},
		{name: "replace", link: "aru-data", mode: "replace"},
		{name: "nested", link: "aru-data/nested", mode: "fail"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := filepath.Join(root, "late-"+tc.name)
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			setPushGate(t, func() { swapDirForSymlink(t, parent, tc.link) })
			_, err := invokeFS(t, "push", fsdecl.PushParams{
				Source: source, Path: filepath.Join(parent, "out.bin"), IfExists: tc.mode,
			}, t.TempDir(), "push-late-"+tc.name, dataDir, []string{root})
			if err == nil || !strings.Contains(err.Error(), "DataDir") {
				t.Fatalf("push error=%v, want DataDir rejection", err)
			}
			assertNoFiles(t, dataDir)
		})
	}
}

func assertNoFiles(t *testing.T, root string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		t.Fatalf("new file in DataDir: %s", path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// 分类必须认 os.Root 的哨兵值，不能只因为文案里有同样的句子。
// 改回 strings.Contains 会把这条普通错误当成逃逸，本测试变红。
func TestRootEscapeMatchesSentinelNotMessage(t *testing.T) {
	if isRootEscape(errors.New("path escapes from parent")) {
		t.Fatal("a new error with the escape text is not the os.Root sentinel")
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, err = root.Open("/")
	if !isRootEscape(err) {
		t.Fatalf("absolute open error=%v, want root escape", err)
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

// 未配置 Roots。判定并 retarget 之后、写入之前，把父目录换成指向 DataDir 的链接。
// if_exists=replace 携带 DataDir 内既有文件的版本：写入钉在原父目录句柄上，该句柄里没有目标，推送被拒，原字节不变。
// 删掉 retarget、改回按路径 stat/rename 时，路径已指向 DataDir，版本匹配并覆盖原文件，本测试变红。
func TestPushUnrootedReplaceRejectsDataDirSwap(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "aru-data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const original = "original-datadir-bytes"
	victim := filepath.Join(dataDir, "out.bin")
	if err := os.WriteFile(victim, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dataDir, filepath.Join(base, ".probe")); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	if err := os.Remove(filepath.Join(base, ".probe")); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(base, "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(source, []byte("overwrite-via-swap"), 0o600); err != nil {
		t.Fatal(err)
	}
	setPushPinnedGate(t, func() { swapDirForSymlink(t, parent, dataDir) })
	_, err := invokeFS(t, "push", fsdecl.PushParams{
		Source: source, Path: filepath.Join(parent, "out.bin"), IfExists: "replace",
		ExpectedVersion: contentVersionForTest(t, victim),
	}, t.TempDir(), "push-unrooted-replace", dataDir, nil)
	if err == nil {
		t.Fatal("replace push succeeded after the parent directory was swapped to DataDir")
	}
	if info, statErr := os.Lstat(parent); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("pause did not replace the parent directory: mode=%v err=%v", info, statErr)
	}
	if got := mustRead(t, victim); got != original {
		t.Fatalf("DataDir file bytes=%q, want %q", got, original)
	}
}

// 未配置 Roots。第一次父句柄判定通过后、再次按路径打开前，把父目录换成指向 DataDir 的链接。
// 第二次打开必须拒绝。删掉第二次 openJudgedParent 后，错误不再提到 DataDir，本测试变红。
func TestPushUnrootedRejectsDataDirSwapBetweenParentOpens(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "aru-data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const original = "original-datadir-bytes"
	victim := filepath.Join(dataDir, "kept.bin")
	if err := os.WriteFile(victim, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dataDir, filepath.Join(base, ".probe")); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	if err := os.Remove(filepath.Join(base, ".probe")); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(base, "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(source, []byte("late-open"), 0o600); err != nil {
		t.Fatal(err)
	}
	setPushGate(t, func() { swapDirForSymlink(t, parent, dataDir) })
	_, err := invokeFS(t, "push", fsdecl.PushParams{
		Source: source, Path: filepath.Join(parent, "kept.bin"), IfExists: "replace",
		ExpectedVersion: contentVersionForTest(t, victim),
	}, t.TempDir(), "push-unrooted-reopen", dataDir, nil)
	if err == nil || !strings.Contains(err.Error(), "DataDir") {
		t.Fatalf("push error=%v, want DataDir rejection", err)
	}
	if info, statErr := os.Lstat(parent); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("pause did not replace the parent directory: mode=%v err=%v", info, statErr)
	}
	if got := mustRead(t, victim); got != original {
		t.Fatalf("DataDir file bytes=%q, want %q", got, original)
	}
}

// retarget 之后才把父目录换成指向 DataDir 的链接（#410）。
// 临时文件和 rename 走已判定的父句柄，字节落在原目录，DataDir 没有新字节。
// 删掉 retarget、改回按路径创建临时文件并 rename 时，DataDir 出现新字节，本测试变红。
func TestPushAfterRetargetDoesNotWriteSwappedDataDir(t *testing.T) {
	const payload = "pinned-parent-bytes"
	t.Run("rooted", func(t *testing.T) {
		root := t.TempDir()
		dataDir := filepath.Join(root, "aru-data")
		if err := os.Mkdir(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("aru-data", filepath.Join(root, ".probe")); err != nil {
			t.Skipf("symlink not available in this test environment: %v", err)
		}
		if err := os.Remove(filepath.Join(root, ".probe")); err != nil {
			t.Fatal(err)
		}
		parent := filepath.Join(root, "parent")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		source := filepath.Join(t.TempDir(), "upload.bin")
		if err := os.WriteFile(source, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		setPushPinnedGate(t, func() { swapDirForSymlink(t, parent, "aru-data") })
		raw, err := invokeFS(t, "push", fsdecl.PushParams{
			Source: source, Path: filepath.Join(parent, "out.bin"), IfExists: "replace",
		}, t.TempDir(), "push-pinned-rooted", dataDir, []string{root})
		invokeResult[fsdecl.PushResult](t, raw, err)
		if got := mustRead(t, filepath.Join(parent+".real", "out.bin")); got != payload {
			t.Fatalf("pinned parent bytes=%q, want %q", got, payload)
		}
		assertNoFiles(t, dataDir)
	})
	t.Run("unrooted", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "aru-data")
		if err := os.Mkdir(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dataDir, filepath.Join(base, ".probe")); err != nil {
			t.Skipf("symlink not available in this test environment: %v", err)
		}
		if err := os.Remove(filepath.Join(base, ".probe")); err != nil {
			t.Fatal(err)
		}
		parent := filepath.Join(base, "parent")
		if err := os.Mkdir(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		source := filepath.Join(t.TempDir(), "upload.bin")
		if err := os.WriteFile(source, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		setPushPinnedGate(t, func() { swapDirForSymlink(t, parent, dataDir) })
		raw, err := invokeFS(t, "push", fsdecl.PushParams{
			Source: source, Path: filepath.Join(parent, "out.bin"), IfExists: "replace",
		}, t.TempDir(), "push-pinned-unrooted", dataDir, nil)
		invokeResult[fsdecl.PushResult](t, raw, err)
		if got := mustRead(t, filepath.Join(parent+".real", "out.bin")); got != payload {
			t.Fatalf("pinned parent bytes=%q, want %q", got, payload)
		}
		assertNoFiles(t, dataDir)
	})
}

// 父目录深于原先的 256 跳上限时 push 仍成功。
// 把 dirInDataDir 的跳数上限改回 256 后，本测试在 DataDir 判定阶段失败变红。
func TestPushSucceedsPastFormerParentWalkLimit(t *testing.T) {
	const depth = 300
	const payload = "deep-ok"
	t.Run("rooted", func(t *testing.T) {
		root := t.TempDir()
		dataDir := filepath.Join(root, "aru-data")
		if err := os.Mkdir(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(nestDirs(t, root, depth), "out.bin")
		source := filepath.Join(t.TempDir(), "upload.bin")
		if err := os.WriteFile(source, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		raw, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target}, t.TempDir(), "push-deep-rooted", dataDir, []string{root})
		invokeResult[fsdecl.PushResult](t, raw, err)
		if got := mustRead(t, target); got != payload {
			t.Fatalf("deep push bytes=%q", got)
		}
	})
	t.Run("unrooted", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "aru-data")
		if err := os.Mkdir(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(nestDirs(t, filepath.Join(base, "tree"), depth), "out.bin")
		source := filepath.Join(t.TempDir(), "upload.bin")
		if err := os.WriteFile(source, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		raw, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target}, t.TempDir(), "push-deep-unrooted", dataDir, nil)
		invokeResult[fsdecl.PushResult](t, raw, err)
		if got := mustRead(t, target); got != payload {
			t.Fatalf("deep push bytes=%q", got)
		}
	})
}

func nestDirs(t *testing.T, root string, depth int) string {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := root
	for i := 0; i < depth; i++ {
		dir = filepath.Join(dir, "d")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func isRootEscape(err error) bool {
	sentinel, sentErr := rootEscapeSentinel()
	if sentErr != nil {
		return false
	}
	return errors.Is(err, sentinel)
}
