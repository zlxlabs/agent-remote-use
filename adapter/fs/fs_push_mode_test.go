package fs

import (
	"bytes"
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

func TestListPreservesPushLikeName(t *testing.T) {
	root := t.TempDir()
	name := ".aru-fs-push-0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(filepath.Join(root, name), []byte("real"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root}, t.TempDir(), "list", "", []string{root})
	listed := invokeResult[fsdecl.ListResult](t, raw, err)
	if len(listed.Entries) != 1 || listed.Entries[0].Name != name {
		t.Fatalf("list entries=%+v", listed.Entries)
	}
}

func TestFSPushPreservesExistingMode(t *testing.T) {
	t.Run("staging-inherits-setgid", func(t *testing.T) {
		root := t.TempDir()
		if runtime.GOOS != "windows" {
			if err := os.Chmod(root, 0o700|os.ModeSetgid); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(root)
			if err != nil || info.Mode()&os.ModeSetgid == 0 {
				t.Fatalf("filesystem did not retain parent setgid: info=%v err=%v", info, err)
			}
		}
		source := filepath.Join(t.TempDir(), "source")
		target := filepath.Join(root, "target")
		if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := pushReplaceErrorClaim(t, source, target, "", contentVersionForTest(t, target), []string{root}, context.Background(), func() error {
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			var staging os.FileInfo
			for _, entry := range entries {
				if isPushTempName(entry.Name()) {
					staging, err = entry.Info()
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			if staging == nil || !staging.IsDir() {
				t.Fatalf("missing staging directory: %v", staging)
			}
			if runtime.GOOS != "windows" && staging.Mode()&os.ModeSetgid == 0 {
				t.Errorf("staging directory lost setgid: %v", staging.Mode())
			}
			if runtime.GOOS == "windows" && staging.Mode().Perm()&0o200 == 0 {
				t.Errorf("staging directory is read-only: %v", staging.Mode())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("new-and-conflict", func(t *testing.T) {
		root := t.TempDir()
		source := filepath.Join(t.TempDir(), "source")
		target := filepath.Join(root, "target")
		baseline := filepath.Join(t.TempDir(), "baseline")
		if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(baseline, []byte("baseline"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target}, t.TempDir(), "new", "", []string{root})
		if err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.Stat(baseline)
		if err != nil {
			t.Fatal(err)
		}
		if before.Mode().Perm() != want.Mode().Perm() {
			t.Fatalf("new mode=%v want=%v", before.Mode(), want.Mode())
		}
		for _, p := range []fsdecl.PushParams{{Source: source, Path: target}, {Source: source, Path: target, IfExists: "replace", ExpectedVersion: "wrong"}} {
			if _, err := invokeFS(t, "push", p, t.TempDir(), "conflict", "", []string{root}); !proto.Is(err, proto.CONFLICT) {
				t.Fatalf("conflict error=%v", err)
			}
		}
		after, err := os.Stat(target)
		if err != nil || after.Mode().Perm() != before.Mode().Perm() || mustRead(t, target) != "new" {
			t.Fatalf("target changed after conflict: info=%v err=%v", after, err)
		}
	})
	for _, mode := range []os.FileMode{0o755, 0o644} {
		t.Run(mode.String(), func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(t.TempDir(), "source")
			target := filepath.Join(root, "target")
			if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("old"), mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, mode); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			_, err = invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: contentVersionForTest(t, target)}, t.TempDir(), "mode", "", []string{root})
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && after.Mode().Perm() != before.Mode().Perm() {
				t.Errorf("mode=%04o want %04o", after.Mode().Perm(), before.Mode().Perm())
			}
			if runtime.GOOS == "windows" && after.Mode().Perm()&0o200 != before.Mode().Perm()&0o200 {
				t.Errorf("write bit changed: %v -> %v", before.Mode(), after.Mode())
			}
			if got := mustRead(t, target); got != "new" {
				t.Errorf("content=%q", got)
			}
		})
	}
	t.Run("publication-boundary", func(t *testing.T) {
		root := t.TempDir()
		source := filepath.Join(t.TempDir(), "source")
		target := filepath.Join(root, "target")
		if err := os.WriteFile(source, bytes.Repeat([]byte("x"), 8<<20), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		params, err := json.Marshal(fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: contentVersionForTest(t, target)})
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := json.Marshal(fsdecl.Internal{Params: params, LeaseDir: t.TempDir(), LeaseID: "lease", DispatchID: "boundary", Roots: []string{root}})
		if err != nil {
			t.Fatal(err)
		}
		inspect := func() {
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			var staging string
			for _, e := range entries {
				if isPushTempName(e.Name()) {
					staging = filepath.Join(root, e.Name())
				}
			}
			if staging == "" {
				t.Fatal("staging directory missing")
			}
			info, err := os.Stat(staging)
			if err != nil {
				t.Fatal(err)
			}
			if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o700) {
				t.Fatalf("staging mode=%v", info.Mode())
			}
			files, err := os.ReadDir(staging)
			if err != nil || len(files) != 1 {
				t.Fatalf("staging entries=%v err=%v", files, err)
			}
			info, err = files[0].Info()
			if err != nil {
				t.Fatal(err)
			}
			if files[0].Name() != "payload" || !info.Mode().IsRegular() {
				t.Fatalf("staged entry=%s mode=%v; want regular payload file", files[0].Name(), info.Mode())
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("staged mode=%v", info.Mode())
			}
		}
		fsPushModeGate = func(*os.File) { inspect() }
		t.Cleanup(func() { fsPushModeGate = nil })
		_, err = (&Adapter{}).InvokeContext(context.Background(), "push", envelope, func() error {
			inspect()
			listRaw, listErr := invokeFS(t, "list", fsdecl.ListParams{Path: root}, t.TempDir(), "list", "", []string{root})
			listed := invokeResult[fsdecl.ListResult](t, listRaw, listErr)
			if len(listed.Entries) != 2 || !isPushTempName(listed.Entries[0].Name) || listed.Entries[1].Name != "target" {
				t.Fatalf("list entries=%+v", listed.Entries)
			}
			waitRaw, waitErr := invokeFS(t, "wait", fsdecl.WaitParams{Dir: root, StableMS: 1, TimeoutSeconds: 2}, t.TempDir(), "wait", "", []string{root})
			waited := invokeResult[fsdecl.WaitResult](t, waitRaw, waitErr)
			if len(waited.Candidates) != 1 || waited.Candidates[0].Name != "target" {
				t.Fatalf("wait candidates=%+v", waited.Candidates)
			}
			return os.Chmod(target, 0o600)
		})
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("final mode=%v", info.Mode())
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 1 {
			t.Fatalf("remaining entries=%v err=%v", entries, err)
		}
	})
	t.Run("failure-cleanup", func(t *testing.T) {
		for _, failure := range []string{"claim", "chmod", "cancel", "nonregular"} {
			t.Run(failure, func(t *testing.T) {
				root := t.TempDir()
				source, target := filepath.Join(t.TempDir(), "source"), filepath.Join(root, "target")
				if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
					t.Fatal(err)
				}
				params, err := json.Marshal(fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: contentVersionForTest(t, target)})
				if err != nil {
					t.Fatal(err)
				}
				envelope, err := json.Marshal(fsdecl.Internal{Params: params, LeaseDir: t.TempDir(), LeaseID: "lease", DispatchID: "failure", Roots: []string{root}})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if failure == "cancel" {
					cancel()
				}
				if failure == "chmod" {
					fsPushModeGate = func(f *os.File) { _ = f.Close() }
					defer func() { fsPushModeGate = nil }()
				}
				_, err = (&Adapter{}).InvokeContext(ctx, "push", envelope, func() error {
					if failure == "claim" {
						return errors.New("claim rejected")
					}
					if failure == "nonregular" {
						if err := os.Remove(target); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(target, 0o700); err != nil {
							t.Fatal(err)
						}
					}
					return nil
				})
				if err == nil {
					t.Fatal("expected failure")
				}
				if failure == "chmod" && !strings.Contains(err.Error(), "push-mode-preserve-failed") {
					t.Fatalf("chmod error=%v", err)
				}
				if failure == "nonregular" && !proto.Is(err, proto.CONFLICT) {
					t.Fatalf("nonregular error=%v", err)
				}
				if failure != "nonregular" && mustRead(t, target) != "old" {
					t.Fatal("target changed")
				}
				entries, readErr := os.ReadDir(root)
				if readErr != nil || len(entries) != 1 || entries[0].Name() != "target" {
					t.Fatalf("remaining=%v err=%v", entries, readErr)
				}
			})
		}
	})
}
