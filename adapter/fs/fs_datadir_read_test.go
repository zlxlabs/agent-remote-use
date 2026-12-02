package fs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestFSReadRejectsDataDirExceptOwnLease(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	own := filepath.Join(data, "leases", "lease-test")
	other := filepath.Join(data, "leases", "lease-test-other")
	for _, dir := range []string{own, other} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	token := filepath.Join(data, "node.token")
	foreign := filepath.Join(other, "input")
	ownFile := filepath.Join(own, "input")
	for _, path := range []string{token, foreign, ownFile} {
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink("data", alias); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []struct {
		name  string
		roots []string
	}{{"no-roots", nil}, {"with-roots", []string{root}}} {
		t.Run(mode.name, func(t *testing.T) {
			for _, path := range []string{token, foreign, filepath.Join(alias, "node.token"), data, other, alias} {
				for tool, params := range map[string]any{
					"stat": fsdecl.StatParams{Path: path}, "list": fsdecl.ListParams{Path: path},
					"pull": fsdecl.PullParams{Path: path}, "wait": fsdecl.WaitParams{Dir: path, StableMS: 1, TimeoutSeconds: 1},
				} {
					out, err := invokeFS(t, tool, params, own, "denied", data, mode.roots)
					if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "DataDir") || out != nil {
						t.Errorf("%s %s: result=%s err=%v; want DataDir denial", tool, path, out, err)
					}
				}
			}
			raw, err := invokeFS(t, "stat", fsdecl.StatParams{Path: ownFile}, own, "stat", data, mode.roots)
			if got := invokeResult[fsdecl.StatResult](t, raw, err); got.Type != "file" || got.Size != 7 {
				t.Fatalf("own stat = %+v", got)
			}
			raw, err = invokeFS(t, "list", fsdecl.ListParams{Path: own, Glob: "input"}, own, "list", data, mode.roots)
			if got := invokeResult[fsdecl.ListResult](t, raw, err); len(got.Entries) != 1 || got.Entries[0].Name != "input" {
				t.Fatalf("own list = %+v", got)
			}
			raw, err = invokeFS(t, "pull", fsdecl.PullParams{Path: ownFile}, own, mode.name, data, mode.roots)
			if got := mustRead(t, invokeResult[fsdecl.PullResult](t, raw, err).File); got != "fixture" {
				t.Fatalf("own pull bytes = %q", got)
			}
		})
	}
}

func TestFSListRejectsProtectedChildWithoutRelaxingRoots(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	out, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Glob: "data"}, t.TempDir(), "list", data, []string{root})
	if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "DataDir") || out != nil {
		t.Errorf("list data: result=%s err=%v; want DataDir denial", out, err)
	}
	// 根外符号链接只按本体列出，不解引用，也不让整表失败；根边界本身不能放松。
	raw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Glob: "outside"}, t.TempDir(), "list", data, []string{root})
	listed := invokeResult[fsdecl.ListResult](t, raw, err)
	if len(listed.Entries) != 1 || listed.Entries[0].Type != "symlink" || listed.Entries[0].ResolvedPath != filepath.Join(root, "outside") {
		t.Fatalf("outside symlink list = %+v; want the link itself, not its target", listed)
	}
	if _, err := invokeFS(t, "list", fsdecl.ListParams{Path: outside}, t.TempDir(), "list", data, []string{root}); !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "outside allowed roots") {
		t.Errorf("list outside target: err=%v; want root denial", err)
	}
}

func TestFSPullRejectsDataDirAfterMappingPause(t *testing.T) {
	root, data, parent := swapFixture(t, "protected-fixture")
	// Put both directories under one configured root; the existing root
	// check alone can't distinguish them after the mapping pause.
	if err := os.Rename(data, filepath.Join(root, "data")); err != nil {
		t.Fatal(err)
	}
	data = filepath.Join(root, "data")
	setOpenGate(t, func() { swapDirForSymlink(t, parent, "data") })
	leaseDir := t.TempDir()
	out, err := invokeFS(t, "pull", fsdecl.PullParams{Path: filepath.Join(parent, "file.txt")}, leaseDir, "swap", data, []string{root})
	if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "DataDir") || out != nil {
		t.Fatalf("pull after mapping pause: result=%s err=%v", out, err)
	}
	assertNoFiles(t, leaseDir)
}
