//go:build linux || darwin

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestUnixLifecycleLockAcrossProcesses(t *testing.T) {
	if flag.NArg() != 0 {
		// 由父测试重入：同步点在真实加锁/解锁完成后，解锁后仍保持进程存活。
		release, err := acquireLifecycleLock(flag.Arg(0))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "locked")
		var signal [1]byte
		if _, err := io.ReadFull(os.Stdin, signal[:]); err != nil {
			t.Fatal(err)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "released")
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUnixLifecycleLockAcrossProcesses$", "--", dir)
	cmd.Env = append(os.Environ(), "ARU_TEST_UNIX_LOCK_HOLDER=1")
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("lock holder process: %v", err)
		}
	})
	messages := bufio.NewScanner(stdout)
	if !messages.Scan() || messages.Text() != "locked" {
		t.Fatalf("lock holder readiness: got %q, scanner error: %v", messages.Text(), messages.Err())
	}

	// 不让持锁进程先退出；若生产代码改成等待锁，则超时杀掉子进程后
	// 最多只会让争抢方取锁成功，无法通过这条 busy 断言。
	release, err := acquireLifecycleLock(dir)
	if release != nil {
		t.Cleanup(func() { release() })
	}
	if !errors.Is(err, errLifecycleBusy) || release != nil {
		t.Fatalf("contending process: got err=%v, release present=%t; want node-lifecycle-busy and no release", err, release != nil)
	}

	// 直接探测磁盘契约，不共享生产侧文件名、偏移量或长度常量。
	probe, err := os.OpenFile(filepath.Join(dir, "node.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	byteLock := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: 1, Len: 1}
	if err := unix.FcntlFlock(probe.Fd(), unix.F_SETLK, &byteLock); !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("byte 1: got %v, want lock conflict", err)
	}
	for _, offset := range []int64{0, 2} {
		byteLock.Start = offset
		if err := unix.FcntlFlock(probe.Fd(), unix.F_SETLK, &byteLock); err != nil {
			t.Fatalf("byte %d must be independently lockable: %v", offset, err)
		}
	}

	if _, err := io.WriteString(stdin, "r"); err != nil {
		t.Fatal(err)
	}
	if !messages.Scan() || messages.Text() != "released" {
		t.Fatalf("lock holder release: got %q, scanner error: %v", messages.Text(), messages.Err())
	}
	afterRelease, err := acquireLifecycleLock(dir)
	if err != nil {
		t.Fatalf("lock should be available after release, while holder is still alive: %v", err)
	}
	if err := afterRelease(); err != nil {
		t.Fatal(err)
	}
}
