//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func init() {
	acquireLifecycleLock = acquireLifecycleLockUnix
}

func nodeLockFilePath(dataDir string) string {
	return filepath.Join(dataDir, nodeLockFilename)
}

func acquireLifecycleLockUnix(dataDir string) (func() error, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create node data dir %s: %w", dataDir, err)
	}
	path := nodeLockFilePath(dataDir)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	// F_SETLK 在 Linux/macOS 上均为非阻塞的进程记录锁。join/leave 各在
	// 独立进程运行，持锁期间不再打开或删除 node.lock；关闭同进程中的
	// 任一同 inode 描述符都会释放该进程的记录锁。
	lock := unix.Flock_t{
		Type: unix.F_WRLCK, Whence: io.SeekStart, Start: int64(nodeLockOffsetLifecycle), Len: 1,
	}
	if err := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &lock); err != nil {
		f.Close()
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAGAIN) {
			return nil, errLifecycleBusy
		}
		return nil, fmt.Errorf("lock %s offset %d: %w", path, lock.Start, err)
	}
	return func() error {
		lock.Type = unix.F_UNLCK
		unlockErr := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &lock)
		closeErr := f.Close()
		return errors.Join(unlockErr, closeErr)
	}, nil
}
