package fs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
					if err := os.Symlink(link, target); err != nil {
						t.Fatal(err)
					}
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
						if err := os.Symlink(link, target); err != nil {
							t.Fatal(err)
						}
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
}

func fmtPushCase(rooted bool, kind string) string {
	if rooted {
		return "rooted/" + kind
	}
	return "unrooted/" + kind
}
