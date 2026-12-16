package fs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestFSPushRejectsFinalSymlink(t *testing.T) {
	t.Run("version-check", checkPushVersionRejectsSymlinkToDataDir)
	t.Run("conflict-and-cancel", checkPushConflictAndCancel)
	t.Run("recheck-swapped-entry", checkSwappedEntryRecheck)
	for _, rooted := range []bool{false, true} {
		for _, kind := range []string{"file-fail", "file-replace", "dangling", "directory"} {
			t.Run(fmtPushCase(rooted, kind), func(t *testing.T) {
				root := t.TempDir()
				source := filepath.Join(t.TempDir(), "source")
				victim := filepath.Join(root, "victim")
				target := filepath.Join(root, "target")
				if err := os.WriteFile(source, []byte("new"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(victim, []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
				link := "victim"
				if kind == "dangling" {
					link = "missing"
				}
				if kind == "directory" {
					link = "."
				}
				makePushSymlink(t, link, target)
				p := fsdecl.PushParams{Source: source, Path: target}
				if kind == "file-replace" {
					p.IfExists = "replace"
					p.ExpectedVersion = contentVersionForTest(t, victim)
				}
				params, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				var roots []string
				if rooted {
					roots = []string{root}
				}
				envelope, err := json.Marshal(fsdecl.Internal{Params: params, LeaseDir: t.TempDir(), LeaseID: "lease-test", DispatchID: "push-test", DataDir: t.TempDir(), Roots: roots})
				if err != nil {
					t.Fatal(err)
				}
				raw, err := (&Adapter{}).InvokeContext(context.Background(), "push", envelope, func() error { return nil })
				if err == nil || !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "push-target-symlink") {
					t.Errorf("result=%s err=%v, want push-target-symlink BAD_REQUEST", raw, err)
				}
				if got, err := os.Readlink(target); err != nil || got != link {
					t.Errorf("link=%q err=%v, want %q", got, err, link)
				}
				if got, err := os.ReadFile(victim); err != nil || string(got) != "old" {
					t.Errorf("victim=%q err=%v", got, err)
				}
				entries, err := os.ReadDir(root)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), pushTempPrefix) {
						t.Errorf("staging remains: %s", entry.Name())
					}
				}
			})
		}
	}
	t.Run("claimed-replace-survives-cancel", func(t *testing.T) {
		root := t.TempDir()
		source, target := filepath.Join(root, "source"), filepath.Join(root, "target")
		if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		params, err := json.Marshal(fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: contentVersionForTest(t, target)})
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := json.Marshal(fsdecl.Internal{Params: params, LeaseDir: t.TempDir(), LeaseID: "lease-test", DispatchID: "claimed", Roots: []string{root}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		raw, err := (&Adapter{}).InvokeContext(ctx, "push", envelope, func() error { cancel(); return nil })
		result := invokeResult[fsdecl.PushResult](t, raw, err)
		if result.Path != target || string(mustRead(t, target)) != "new" {
			t.Fatalf("claimed result=%+v", result)
		}
	})
	t.Run("parent-and-root-boundaries", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		source := filepath.Join(t.TempDir(), "source")
		if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "real")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		parentLink := filepath.Join(root, "parent-link")
		makePushSymlink(t, "real", parentLink)
		raw, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: filepath.Join(parentLink, "new")}, t.TempDir(), "parent-link", t.TempDir(), []string{root})
		result := invokeResult[fsdecl.PushResult](t, raw, err)
		if result.Path != filepath.Join(dir, "new") || string(mustRead(t, result.Path)) != "new" {
			t.Fatalf("parent link result=%+v", result)
		}
		outside := t.TempDir()
		link := filepath.Join(outside, "link")
		makePushSymlink(t, result.Path, link)
		_, err = invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: link, IfExists: "replace", ExpectedVersion: result.Version}, t.TempDir(), "outside-link", t.TempDir(), []string{root})
		if !proto.Is(err, proto.BAD_REQUEST) || strings.Contains(err.Error(), "push-target-symlink") {
			t.Fatalf("outside link error=%v", err)
		}
		if got, err := os.Readlink(link); err != nil || got != result.Path || string(mustRead(t, result.Path)) != "new" {
			t.Fatalf("outside link=%q err=%v", got, err)
		}
		for _, path := range []string{root, filepath.VolumeName(root) + string(filepath.Separator)} {
			_, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: path, IfExists: "replace"}, t.TempDir(), "root-target", "", []string{path})
			if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "push target must be a regular file") {
				t.Errorf("root %q error=%v", path, err)
			}
		}
	})
}

// Creating symbolic links requires the corresponding OS privilege, including on Windows.
func makePushSymlink(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		t.Fatal(err)
	}
}

func fmtPushCase(rooted bool, kind string) string {
	if rooted {
		return "rooted/" + kind
	}
	return "unrooted/" + kind
}

// 检查之后、打开之前把末段换成指向 DataDir 文件的链接时，
// push 计算版本必须因目录项身份不符而返回 CONFLICT，不能把 DataDir 文件的哈希交给调用方。
// push=false 用同一输入仍能算出该哈希，证明用例确实跟随了链接，而不是提前打开失败。
func checkPushVersionRejectsSymlinkToDataDir(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dataDir, "secret")
	const secretBytes = "datadir-secret"
	if err := os.WriteFile(secret, []byte(secretBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(root, "target")
	if err := os.WriteFile(targetPath, []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}
	target, err := bindPushPath(targetPath, &fsdecl.Internal{DataDir: dataDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := target.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := os.Remove(targetPath); err != nil {
		t.Fatal(err)
	}
	linkTarget := filepath.Join("data", "secret")
	makePushSymlink(t, linkTarget, targetPath)
	info, err := target.stat()
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("stat mode=%v, want the regular file reached through the link", info.Mode())
	}
	version, err := versionForPathChecked(context.Background(), target, info, true)
	if version != "" || !proto.Is(err, proto.CONFLICT) {
		t.Fatalf("push version=%q err=%v, want empty CONFLICT", version, err)
	}
	want := contentVersionForTest(t, secret)
	got, err := versionForPathChecked(context.Background(), target, info, false)
	if err != nil || got != want {
		t.Fatalf("non-push version=%q err=%v, want %s", got, err, want)
	}
	source := filepath.Join(root, "source")
	if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	realErr := pushReplaceError(t, source, targetPath, dataDir, want)
	wrongErr := pushReplaceError(t, source, targetPath, dataDir, "sha256:0000000000000000000000000000000000000000000000000000000000000000")
	if realErr == nil || wrongErr == nil {
		t.Fatalf("missing checked symlink error: real=%v wrong=%v", realErr, wrongErr)
	}
	if realErr.Error() != wrongErr.Error() || !strings.Contains(realErr.Error(), "push-target-symlink") {
		t.Fatalf("checked symlink errors real=%v wrong=%v, want the same push-target-symlink text", realErr, wrongErr)
	}
	if got := mustRead(t, secret); got != secretBytes {
		t.Fatalf("secret=%q", got)
	}
	if got, err := os.Readlink(targetPath); err != nil || got != linkTarget {
		t.Fatalf("link=%q err=%v", got, err)
	}
}

func checkPushConflictAndCancel(t *testing.T) {
	t.Run("version-conflict", func(t *testing.T) {
		root, source, target := pushReplaceFixture(t)
		claimed := false
		err := pushReplaceErrorClaim(t, source, target, t.TempDir(), "sha256:wrong", nil, context.Background(), func() error {
			claimed = true
			return nil
		})
		if claimed || !proto.Is(err, proto.CONFLICT) || mustRead(t, target) != "old" {
			t.Fatalf("claimed=%v err=%v target=%q", claimed, err, mustRead(t, target))
		}
		if names := pushTempNames(t, root); len(names) != 0 {
			t.Fatalf("staging remains: %v", names)
		}
	})
	t.Run("cancel-during-recheck", func(t *testing.T) {
		root, source, target := pushReplaceFixture(t)
		ctx := &cancelDuringPushRecheck{Context: context.Background(), dir: root}
		claimed := false
		err := pushReplaceErrorClaim(t, source, target, t.TempDir(), contentVersionForTest(t, target), []string{root}, ctx, func() error {
			claimed = true
			return nil
		})
		if !ctx.hit || claimed || !errors.Is(err, context.Canceled) || mustRead(t, target) != "old" {
			t.Fatalf("hit=%v claimed=%v err=%v target=%q", ctx.hit, claimed, err, mustRead(t, target))
		}
		if names := pushTempNames(t, root); len(names) != 0 {
			t.Fatalf("staging remains: %v", names)
		}
	})
}

func pushReplaceFixture(t *testing.T) (root, source, target string) {
	t.Helper()
	root = t.TempDir()
	source = filepath.Join(root, "source")
	target = filepath.Join(root, "target")
	if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, source, target
}

func pushReplaceError(t *testing.T, source, path, dataDir, expected string) error {
	t.Helper()
	return pushReplaceErrorClaim(t, source, path, dataDir, expected, nil, context.Background(), func() error { return nil })
}

func pushReplaceErrorClaim(t *testing.T, source, path, dataDir, expected string, roots []string, ctx context.Context, claim func() error) error {
	t.Helper()
	params, err := json.Marshal(fsdecl.PushParams{Source: source, Path: path, IfExists: "replace", ExpectedVersion: expected})
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := json.Marshal(fsdecl.Internal{
		Params: params, LeaseDir: t.TempDir(), LeaseID: "lease-test", DispatchID: "push-recheck",
		DataDir: dataDir, Roots: roots,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = (&Adapter{}).InvokeContext(ctx, "push", envelope, claim)
	return err
}

// cancelDuringPushRecheck 只在复核闭包读目标时取消。暂存文件已经存在，但初次版本计算和复制都不经过这个闭包。
type cancelDuringPushRecheck struct {
	context.Context
	dir string
	hit bool
}

func (c *cancelDuringPushRecheck) Err() error {
	if c.hit {
		return context.Canceled
	}
	if !pushStagingPresent(c.dir) || !stackContains(".pushFile.func") {
		return nil
	}
	c.hit = true
	return context.Canceled
}

func stackContains(fragment string) bool {
	var pcs [32]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, fragment) {
			return true
		}
		if !more {
			return false
		}
	}
}

func pushStagingPresent(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), pushTempPrefix) {
			return true
		}
	}
	return false
}

func pushTempNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), pushTempPrefix) {
			names = append(names, entry.Name())
		}
	}
	return names
}

// swapDuringStaging replaces the target after the initial version check, before recheck.
type swapDuringStaging struct {
	context.Context
	t           *testing.T
	dir, target string
	hit         bool
}

func (c *swapDuringStaging) Err() error {
	if !c.hit && pushStagingPresent(c.dir) && stackContains(".stagePush") {
		c.hit = true
		if err := os.Remove(c.target); err != nil {
			c.t.Fatal(err)
		}
		makePushSymlink(c.t, filepath.Join("data", "secret"), c.target)
	}
	return c.Context.Err()
}

func checkSwappedEntryRecheck(t *testing.T) {
	var errorsSeen []string
	for _, secret := range []string{"old", "different"} {
		root, source, target := pushReplaceFixture(t)
		data := filepath.Join(root, "data")
		if err := os.Mkdir(data, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(data, "secret"), []byte(secret), 0600); err != nil {
			t.Fatal(err)
		}
		ctx := &swapDuringStaging{Context: context.Background(), t: t, dir: root, target: target}
		claimed := false
		err := pushReplaceErrorClaim(t, source, target, data, contentVersionForTest(t, target), []string{root}, ctx, func() error { claimed = true; return nil })
		if err == nil {
			t.Fatal("missing conflict error")
		}
		if !ctx.hit || claimed || !proto.Is(err, proto.CONFLICT) || strings.Contains(err.Error(), "sha256:") {
			t.Fatalf("hit=%v claimed=%v err=%v", ctx.hit, claimed, err)
		}
		if got := mustRead(t, filepath.Join(data, "secret")); got != secret {
			t.Fatalf("secret changed: %q", got)
		}
		if got, err := os.Readlink(target); err != nil || got != filepath.Join("data", "secret") {
			t.Fatalf("link=%q err=%v", got, err)
		}
		errorsSeen = append(errorsSeen, err.Error())
	}
	if errorsSeen[0] != errorsSeen[1] {
		t.Fatalf("errors differ when expected version matches secret: %q vs %q", errorsSeen[0], errorsSeen[1])
	}
}

// createPushLinkDuringStaging inserts a directory entry after the initial check.
type createPushLinkDuringStaging struct {
	context.Context
	t                 *testing.T
	dir, target, link string
	hit               bool
}

func (c *createPushLinkDuringStaging) Err() error {
	if !c.hit && pushStagingPresent(c.dir) && stackContains(".stagePush") {
		c.hit = true
		makePushSymlink(c.t, c.link, c.target)
	}
	return c.Context.Err()
}

func TestFSPushReplaceMissingTargetRecheck(t *testing.T) {
	for _, rooted := range []bool{false, true} {
		for _, kind := range []string{"dangling", "file", "missing"} {
			t.Run(fmtPushCase(rooted, kind), func(t *testing.T) {
				root := t.TempDir()
				source, target, victim := filepath.Join(root, "source"), filepath.Join(root, "target"), filepath.Join(root, "victim")
				if err := os.WriteFile(source, []byte("new"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(victim, []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
				link := "absent"
				if kind == "file" {
					link = "victim"
				}
				var roots []string
				if rooted {
					roots = []string{root}
				}
				params, err := json.Marshal(fsdecl.PushParams{Source: source, Path: target, IfExists: "replace"})
				if err != nil {
					t.Fatal(err)
				}
				envelope, err := json.Marshal(fsdecl.Internal{Params: params, LeaseDir: t.TempDir(), LeaseID: "lease-test", DispatchID: "missing-recheck", DataDir: t.TempDir(), Roots: roots})
				if err != nil {
					t.Fatal(err)
				}
				var ctx context.Context = context.Background()
				var gate *createPushLinkDuringStaging
				if kind != "missing" {
					gate = &createPushLinkDuringStaging{Context: ctx, t: t, dir: root, target: target, link: link}
					ctx = gate
				}
				claimed := false
				raw, err := (&Adapter{}).InvokeContext(ctx, "push", envelope, func() error { claimed = true; return nil })
				if kind == "missing" {
					result := invokeResult[fsdecl.PushResult](t, raw, err)
					if !claimed || result.Path != target || mustRead(t, target) != "new" {
						t.Fatalf("claimed=%v result=%+v", claimed, result)
					}
				} else {
					if !gate.hit || claimed || !proto.Is(err, proto.CONFLICT) {
						t.Errorf("hit=%v claimed=%v result=%s err=%v; want CONFLICT", gate.hit, claimed, raw, err)
					}
					if got, err := os.Readlink(target); err != nil || got != link {
						t.Errorf("link=%q err=%v want=%q", got, err, link)
					}
				}
				if got := mustRead(t, victim); got != "old" {
					t.Errorf("victim=%q", got)
				}
				if names := pushTempNames(t, root); len(names) != 0 {
					t.Errorf("staging remains: %v", names)
				}
			})
		}
	}
}
