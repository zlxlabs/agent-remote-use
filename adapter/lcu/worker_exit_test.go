package lcu

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestWorkerExitClassificationOrdersWaitAndClose(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		waitFirst    bool
	}{
		{name: "wait before close reports loss", script: `exit 0`, waitFirst: true},
		{name: "close before wait is intentional", script: `read -r line; exit 0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-c", tc.script)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			closed := make(chan struct{})
			w := &lcuWorker{cmd: cmd, stdin: observedWorkerStdin{stdin, closed}, wait: make(chan struct{})}
			var waitErr error
			if tc.waitFirst {
				// Pause the real waiter exactly after Wait but before publication.
				waitErr = cmd.Wait()
			}
			closeResult := make(chan error, 1)
			go func() { closeResult <- w.close() }()
			awaitLCU(t, closed) // close has classified its intent and reached stdin.
			if !tc.waitFirst {
				// The process can't exit until stdin is closed in this case.
				waitErr = cmd.Wait()
			}
			w.publishExit(waitErr)
			if err := awaitLCU(t, closeResult); err != nil {
				t.Fatal(err)
			}

			// Run the observer to completion, so absence of loss isn't a timing guess.
			var calls int
			w.reportExit("lease", func(resource, lease string) {
				calls++
				if resource != "desktop:lcu" || lease != "lease" {
					t.Fatalf("onLost(%q, %q)", resource, lease)
				}
			})
			if tc.waitFirst && calls != 1 || !tc.waitFirst && calls != 0 {
				t.Fatalf("onLost called %d times with Wait first=%t", calls, tc.waitFirst)
			}
		})
	}
}

type observedWorkerStdin struct {
	io.WriteCloser
	closed chan struct{}
}

func (s observedWorkerStdin) Close() error {
	err := s.WriteCloser.Close()
	close(s.closed)
	return err
}

// 上游忽略 stdin 关闭时 close 必须有界：节点回收与管理员 clear 都等这条路径，
// 无限阻塞就是把两者一起锁死到重启节点（#449 C2）。改坏 close 的有界等待
// （例如改回裸 <-w.wait）会红：close 不再返回。
func TestCloseKillsWorkerThatIgnoresStdinClose(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exec sleep 60")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w := &lcuWorker{cmd: cmd, stdin: stdin, wait: make(chan struct{})}
	go func() { w.publishExit(cmd.Wait()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- w.closeContext(ctx) }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("close of a worker that ignores stdin EOF: %v", err)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("close blocked on a worker that ignores stdin EOF")
	}
	// 进程必须真的不在了：SIGKILL 之后 Signal(0) 报 ErrProcessDone。
	if err := cmd.Process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("worker still running after close: %v", err)
	}
}
