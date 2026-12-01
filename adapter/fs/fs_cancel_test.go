package fs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// waitObservedContext signals that wait reached its interruptible poll, not
// merely that the invocation goroutine was scheduled.
type waitObservedContext struct {
	context.Context
	polling chan struct{}
}

func (c waitObservedContext) Done() <-chan struct{} {
	select {
	case c.polling <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestFSWaitCancelInterruptsPoll(t *testing.T) {
	root := t.TempDir()
	raw, err := json.Marshal(fsdecl.WaitParams{Dir: root, StableMS: 30_000, TimeoutSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	in, err := json.Marshal(fsdecl.Internal{
		Params: raw, LeaseDir: t.TempDir(), LeaseID: "lease", DispatchID: "wait", Roots: []string{root},
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(deadline)
	defer cancel()
	polling := make(chan struct{}, 1)
	type response struct {
		raw []byte
		err error
	}
	done := make(chan response, 1)
	go func() {
		raw, err := (&Adapter{}).InvokeContext(waitObservedContext{ctx, polling}, "wait", in, nil)
		done <- response{raw, err}
	}()
	select {
	case <-polling:
	case got := <-done:
		t.Fatalf("wait returned before polling: %s, %v", got.raw, got.err)
	case <-deadline.Done():
		t.Fatal("wait did not enter a cancellable poll")
	}
	cancel()
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) || len(got.raw) != 0 {
			t.Fatalf("wait returned %s, %v; want cancellation with no result", got.raw, got.err)
		}
	case <-deadline.Done():
		t.Fatal("wait did not exit on cancellation")
	}
}
