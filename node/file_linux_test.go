//go:build linux

package node

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestUploadArtifactZeroSizeWithContent(t *testing.T) {
	fg := newFakeGateway(t)
	n := newNodeForTest(t, fg.srv.URL, nil)
	// procfs 常规文件 stat 大小为 0，但读得出内容。
	const path = "/proc/self/status"
	id, err := n.uploadArtifact(&callEnv{n: n, DispatchID: "d1"}, path)
	if id != "" || err == nil || !strings.Contains(err.Error(), "artifact-size-mismatch") {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("error contains path: %v", err)
	}
	fg.mu.Lock()
	defer fg.mu.Unlock()
	if len(fg.artifacts) != 0 {
		t.Fatalf("gateway received %d uploads", len(fg.artifacts))
	}
}

func TestInputFileHashCancel(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("original"), "input")
	n := newNodeForTest(t, fg.srv.URL, nil)
	n.fetchBuf = 8
	grantLease(n, "L1")
	path, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1"}, "f_test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %s: %v", output, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1", ctx: ctx}, "f_test")
		errCh <- err
	}()
	// 写端不关闭，校验读不到 EOF。先等读端吃掉一整块，再取消，避免取消发生在第一次读取之前。
	writer, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.Write([]byte("12345678")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		pending, err := unix.IoctlGetInt(int(writer.Fd()), unix.TIOCINQ)
		if err != nil {
			t.Fatal(err)
		}
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reader did not consume the first chunk")
		}
		runtime.Gosched()
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "CANCELED") {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hash not canceled")
	}
	if fg.fetchCount() != 1 {
		t.Fatalf("downloads=%d, want no refresh after cancel", fg.fetchCount())
	}
}
