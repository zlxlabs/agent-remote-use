package fs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestFSPushPreservesExistingMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o755, 0o644} {
		t.Run(mode.String(), func(t *testing.T) {
			root, source, target := pushReplaceFixture(t)
			if err := os.Chmod(target, mode); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if err := pushReplaceError(t, source, target, "", contentVersionForTest(t, target)); err != nil {
				t.Fatal(err)
			}
			after, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && after.Mode().Perm() != before.Mode().Perm() {
				t.Errorf("mode=%04o want %04o", after.Mode().Perm(), before.Mode().Perm())
			}
			if got := mustRead(t, target); got != "new" {
				t.Errorf("content=%q", got)
			}
			if names := pushTempNames(t, root); len(names) != 0 {
				t.Errorf("staging remains: %v", names)
			}
		})
	}
	t.Run("publication-boundaries", func(t *testing.T) {
		root, source, target := pushReplaceFixture(t)
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		inspect := func() {
			names := pushTempNames(t, root)
			if len(names) != 1 {
				t.Fatalf("staging=%v", names)
			}
			info, err := os.Stat(filepath.Join(root, names[0]))
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("staging mode=%v", info.Mode())
			}
			info, err = os.Stat(target)
			if err != nil || mustRead(t, target) != "old" {
				t.Fatalf("target=%v err=%v", info, err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
				t.Fatalf("target mode=%v", info.Mode())
			}
		}
		fsPushModeGate = func(stage string, _ *os.File) {
			if stage == "before-rename" {
				inspect()
				seen[stage] = true
				if err := os.Chmod(target, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		t.Cleanup(func() { fsPushModeGate = nil })
		err := pushReplaceErrorClaim(t, source, target, "", contentVersionForTest(t, target), []string{root}, context.Background(), func() error { inspect(); seen["claim"] = true; return nil })
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(target)
		if err != nil || mustRead(t, target) != "new" || !seen["claim"] {
			t.Fatalf("target=%v err=%v seen=%v", info, err, seen)
		}
		if runtime.GOOS != "windows" && (!seen["before-rename"] || info.Mode().Perm() != 0o600) {
			t.Fatalf("mode=%v seen=%v", info.Mode(), seen)
		}
	})
	t.Run("post-publication", func(t *testing.T) {
		for _, scenario := range []string{"swap", "chmod-failure"} {
			t.Run(scenario, func(t *testing.T) {
				root, source, target := pushReplaceFixture(t)
				if err := os.Chmod(target, 0o755); err != nil {
					t.Fatal(err)
				}
				seen := false
				fsPushModeGate = func(stage string, f *os.File) {
					if stage != "published" {
						return
					}
					seen = true
					if scenario == "chmod-failure" {
						if err := f.Close(); err != nil {
							t.Fatal(err)
						}
						return
					}
					if err := os.Rename(target, filepath.Join(root, "published")); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(target, []byte("other"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				t.Cleanup(func() { fsPushModeGate = nil })
				err := pushReplaceError(t, source, target, "", contentVersionForTest(t, target))
				if runtime.GOOS == "windows" {
					if err != nil || mustRead(t, target) != "new" || seen {
						t.Fatalf("err=%v seen=%v", err, seen)
					}
					return
				}
				if !seen {
					t.Fatal("publication gate not reached")
				}
				info, statErr := os.Stat(target)
				if statErr != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("target=%v err=%v", info, statErr)
				}
				if scenario == "chmod-failure" {
					if err == nil || !strings.Contains(err.Error(), "push-mode-preserve-failed") || !strings.Contains(err.Error(), "content already replaced") || !strings.Contains(err.Error(), "push-close-failed") || mustRead(t, target) != "new" {
						t.Fatalf("err=%v", err)
					}
				} else {
					if err != nil || mustRead(t, target) != "other" || mustRead(t, filepath.Join(root, "published")) != "new" {
						t.Fatalf("err=%v", err)
					}
					published, statErr := os.Stat(filepath.Join(root, "published"))
					if statErr != nil || published.Mode().Perm() != 0o755 {
						t.Fatalf("published=%v err=%v", published, statErr)
					}
				}
				if names := pushTempNames(t, root); len(names) != 0 {
					t.Fatalf("staging=%v", names)
				}
			})
		}
	})
	t.Run("failures", func(t *testing.T) {
		for _, scenario := range []string{"precheck", "claim", "cancel", "directory"} {
			t.Run(scenario, func(t *testing.T) {
				root, source, target := pushReplaceFixture(t)
				if err := os.Chmod(target, 0o644); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if scenario == "cancel" {
					cancel()
				}
				claimed := false
				fsPushModeGate = func(stage string, f *os.File) {
					if scenario == "precheck" && stage == "precheck" {
						if err := f.Close(); err != nil {
							t.Fatal(err)
						}
					}
				}
				t.Cleanup(func() { fsPushModeGate = nil })
				err := pushReplaceErrorClaim(t, source, target, "", contentVersionForTest(t, target), []string{root}, ctx, func() error {
					claimed = true
					if scenario == "claim" {
						return errors.New("claim rejected")
					}
					if scenario == "directory" {
						if err := os.Rename(target, filepath.Join(root, "old")); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(target, 0o700); err != nil {
							t.Fatal(err)
						}
					}
					return nil
				})
				if runtime.GOOS == "windows" && scenario == "precheck" {
					if err != nil || !claimed || mustRead(t, target) != "new" || len(pushTempNames(t, root)) != 0 {
						t.Fatalf("err=%v claimed=%v", err, claimed)
					}
					return
				}
				if err == nil {
					t.Fatal("expected error")
				}
				if scenario == "precheck" && claimed {
					t.Fatal("claim reached after precheck failure")
				}
				if scenario == "directory" && runtime.GOOS != "windows" && !proto.Is(err, proto.CONFLICT) {
					t.Fatalf("err=%v", err)
				}
				old := target
				if scenario == "directory" {
					old = filepath.Join(root, "old")
				}
				info, statErr := os.Stat(old)
				if statErr != nil || mustRead(t, old) != "old" || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o644) {
					t.Fatalf("old=%v err=%v", info, statErr)
				}
				if names := pushTempNames(t, root); len(names) != 0 {
					t.Fatalf("staging=%v", names)
				}
			})
		}
	})
	t.Run("new-and-conflict", func(t *testing.T) {
		root, source, target := pushReplaceFixture(t)
		if err := os.Remove(target); err != nil {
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
		if runtime.GOOS != "windows" && before.Mode().Perm() != 0o600 {
			t.Fatalf("mode=%v", before.Mode())
		}
		for _, p := range []fsdecl.PushParams{{Source: source, Path: target}, {Source: source, Path: target, IfExists: "replace", ExpectedVersion: "wrong"}} {
			if _, err := invokeFS(t, "push", p, t.TempDir(), "conflict", "", []string{root}); !proto.Is(err, proto.CONFLICT) {
				t.Fatalf("err=%v", err)
			}
		}
		after, err := os.Stat(target)
		if err != nil || before.Mode().Perm() != after.Mode().Perm() || mustRead(t, target) != "new" {
			t.Fatalf("after=%v err=%v", after, err)
		}
	})
}
