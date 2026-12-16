package fs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestFSPushRejectsFinalSymlink(t *testing.T) {
	for _, rooted := range []bool{false, true} {
		for _, kind := range []string{"file-fail", "file-replace", "dangling", "directory", "late"} {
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
				if kind != "late" {
					makePushSymlink(t, link, target)
				} else if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
				p := fsdecl.PushParams{Source: source, Path: target}
				if kind == "file-replace" || kind == "late" {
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
				raw, err := (&Adapter{}).InvokeContext(context.Background(), "push", envelope, func() error {
					if kind == "late" {
						if err := os.Remove(target); err != nil {
							t.Fatal(err)
						}
						makePushSymlink(t, link, target)
					}
					return nil
				})
				if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "push-target-symlink") {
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

func makePushSymlink(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skipf("symlink privilege unavailable: %v", err)
		}
		t.Fatal(err)
	}
}

func fmtPushCase(rooted bool, kind string) string {
	if rooted {
		return "rooted/" + kind
	}
	return "unrooted/" + kind
}
