package fs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
)

func TestFSPullCancelDiscardsSnapshot(t *testing.T) {
	root, leaseDir := t.TempDir(), t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.WriteFile(source, []byte("snapshot source"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	setOpenGate(t, cancel) // Cancel once the real pull is opening the source.
	params := fsdecl.PullParams{Path: source}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	in, err := json.Marshal(fsdecl.Internal{
		Params: raw, LeaseDir: leaseDir, LeaseID: "lease", DispatchID: "pull", Roots: []string{root},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := (&Adapter{}).InvokeContext(ctx, "pull", in, nil)
	if !errors.Is(err, context.Canceled) || len(result) != 0 {
		t.Errorf("pull result=%s err=%v, want cancellation with no result", result, err)
	}
	if _, err := os.Stat(filepath.Join(leaseDir, "out", "pull", "file")); !os.IsNotExist(err) {
		t.Fatalf("canceled pull did not discard the snapshot: %v", err)
	}
}
