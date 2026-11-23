//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/zlxlabs/agent-remote-use/node"
)

// Windows 计划任务启动模式（node.TaskRunFlag 注入，#303）：接管 stdout/
// stderr 写数据目录日志，父退出即取消 Node.Run。

// taskParentUnavailable 是父进程身份验证失败的可见性标记。
const taskParentUnavailable = "task-parent-unavailable"

// taskParentHandle 供取锁后同步复查；异步等待仍用同一句柄。
var taskParentHandle windows.Handle

// startTaskRun 完成任务模式前置；ctx 以 WithCancelCause 承载等待结论（cause
// nil = 确证 WAIT_OBJECT_0 且清理成功），Run 返回后经 Cause 原子读取。
func startTaskRun(dataDir string) (context.Context, error) {
	if err := redirectTaskLogs(dataDir); err != nil {
		return nil, err
	}
	handle, err := openVerifiedTaskParent()
	if err != nil {
		return nil, err
	}
	taskParentHandle = handle
	runCtx, cancel := context.WithCancelCause(context.Background())
	go func() { // 句柄所有权移交本 goroutine：wait 返回后才关闭。
		event, waitErr := windows.WaitForSingleObject(handle, windows.INFINITE)
		closeErr := windows.CloseHandle(handle)
		if waitErr == nil && event != windows.WAIT_OBJECT_0 {
			waitErr = fmt.Errorf("wait ended with state %#x", event)
		}
		var cause error
		if waitErr != nil {
			cause = fmt.Errorf("%s: waiting on parent process: %w", taskParentUnavailable, waitErr)
		}
		if closeErr != nil {
			cause = errors.Join(cause, fmt.Errorf("%s: close parent process handle: %w", taskParentUnavailable, closeErr))
		}
		cancel(cause)
	}()
	return runCtx, nil
}

func recheckTaskParentWindows() error {
	if taskParentHandle == 0 {
		return fmt.Errorf("%s: missing parent handle after lock", taskParentUnavailable)
	}
	event, err := windows.WaitForSingleObject(taskParentHandle, 0)
	if err != nil {
		return fmt.Errorf("%s: recheck parent process: %w", taskParentUnavailable, err)
	}
	switch event {
	case windows.WAIT_OBJECT_0:
		return fmt.Errorf("%s: parent process already exited", taskParentUnavailable)
	case uint32(windows.WAIT_TIMEOUT):
		return nil
	default:
		return fmt.Errorf("%s: recheck parent wait state %#x", taskParentUnavailable, event)
	}
}

// redirectTaskLogs 把 stdout/stderr 追加重定向到 NodeLogPaths 的真实路径。
// SetStdHandle 管 OS 句柄（runtime crash 与子进程继承跟随）；os.Stdout/
// os.Stderr 管 Go 层 fmt；log.SetOutput 管 proto.Log 的标准 log。
func redirectTaskLogs(dataDir string) error {
	outLog, errLog := node.NodeLogPaths("windows", dataDir)
	var std [2]*os.File
	for i, path := range [2]string{outLog, errLog} {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("open node log %s: %w", path, err)
		}
		std[i] = f
	}
	for i, h := range [2]uint32{windows.STD_OUTPUT_HANDLE, windows.STD_ERROR_HANDLE} {
		if err := windows.SetStdHandle(h, windows.Handle(std[i].Fd())); err != nil {
			return fmt.Errorf("redirect std handle %d: %w", i, err)
		}
	}
	os.Stdout, os.Stderr = std[0], std[1]
	log.SetOutput(std[1])
	return nil
}

// openVerifiedTaskParent validates and opens the original parent handle for wait.
func openVerifiedTaskParent() (windows.Handle, error) {
	parentPID := os.Getppid()
	if parentPID <= 0 {
		return 0, fmt.Errorf("%s: get parent process ID: %d", taskParentUnavailable, parentPID)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(parentPID))
	if err != nil {
		return 0, fmt.Errorf("%s: open parent process %d: %w", taskParentUnavailable, parentPID, err)
	}
	err = func() error {
		buf := make([]uint16, windows.MAX_PATH)
		n := uint32(len(buf))
		if err := windows.QueryFullProcessImageName(handle, 0, &buf[0], &n); err != nil {
			return fmt.Errorf("%s: query parent process %d image: %w", taskParentUnavailable, parentPID, err)
		}
		parentImage := windows.UTF16ToString(buf[:n])
		var parentTimes, selfTimes [4]windows.Filetime
		if err := windows.GetProcessTimes(handle, &parentTimes[0], &parentTimes[1], &parentTimes[2], &parentTimes[3]); err != nil {
			return fmt.Errorf("%s: query parent process %d creation time: %w", taskParentUnavailable, parentPID, err)
		}
		parentSession := uint32(0)
		if err := windows.ProcessIdToSessionId(uint32(parentPID), &parentSession); err != nil {
			return fmt.Errorf("%s: query parent process %d session: %w", taskParentUnavailable, parentPID, err)
		}
		if err := windows.GetProcessTimes(windows.CurrentProcess(), &selfTimes[0], &selfTimes[1], &selfTimes[2], &selfTimes[3]); err != nil {
			return fmt.Errorf("%s: query current process creation time: %w", taskParentUnavailable, err)
		}
		selfSession := uint32(0)
		if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &selfSession); err != nil {
			return fmt.Errorf("%s: query current process session: %w", taskParentUnavailable, err)
		}
		conhostDir, err := windows.GetSystemDirectory()
		if err != nil {
			return fmt.Errorf("%s: resolve system directory: %w", taskParentUnavailable, err)
		}
		conhostPath := filepath.Join(conhostDir, "conhost.exe")
		if parentTimes[0].Nanoseconds() >= selfTimes[0].Nanoseconds() {
			return fmt.Errorf("%s: parent process %d is not older than current process; parent PID likely reused", taskParentUnavailable, parentPID)
		}
		if !strings.EqualFold(parentImage, conhostPath) {
			return fmt.Errorf("%s: parent process %d image is %q, want %q", taskParentUnavailable, parentPID, parentImage, conhostPath)
		}
		if parentSession != selfSession {
			return fmt.Errorf("%s: parent process %d session %d differs from current session %d", taskParentUnavailable, parentPID, parentSession, selfSession)
		}
		return nil
	}()
	if err != nil {
		if closeErr := windows.CloseHandle(handle); closeErr != nil {
			err = fmt.Errorf("%w (close parent process handle: %v)", err, closeErr)
		}
		return 0, err
	}
	return handle, nil
}
