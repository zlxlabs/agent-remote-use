//go:build windows

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/zlxlabs/agent-remote-use/node"
)

// Windows 计划任务启动模式（node.TaskRunFlag 注入，#303）：接管 stdout/
// stderr 写数据目录日志，父退出即取消 Node.Run。

// taskParentUnavailable 是父进程身份验证失败的可见性标记（锁定于测试）。
const taskParentUnavailable = "task-parent-unavailable"

// taskParentFacts 聚合一个进程的身份事实；父/子两侧同型。
type taskParentFacts struct {
	PID     uint32
	Image   string
	Created time.Time
	Session uint32
}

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
	runCtx, cancel := context.WithCancelCause(context.Background())
	go func() { // 句柄所有权移交本 goroutine：wait 返回后才关闭。
		event, waitErr := windows.WaitForSingleObject(handle, windows.INFINITE)
		closeErr := windows.CloseHandle(handle)
		if waitErr == nil && event != windows.WAIT_OBJECT_0 {
			waitErr = fmt.Errorf("wait ended with state %#x", event)
		}
		switch {
		case waitErr != nil:
			cancel(fmt.Errorf("%s: waiting on parent process: %w", taskParentUnavailable, waitErr))
		case closeErr != nil:
			cancel(fmt.Errorf("%s: close parent process handle: %w", taskParentUnavailable, closeErr))
		default:
			cancel(nil)
		}
	}()
	return runCtx, nil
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

// openVerifiedTaskParent 找父 PID、打开仅 SYNCHRONIZE|
// PROCESS_QUERY_LIMITED_INFORMATION 的句柄并纯判定；失败就地关闭句柄。
func openVerifiedTaskParent() (windows.Handle, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, fmt.Errorf("%s: process snapshot: %w", taskParentUnavailable, err)
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	parentPID := uint32(0)
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if entry.ProcessID == uint32(os.Getpid()) {
			parentPID = entry.ParentProcessID
			break
		}
	}
	if parentPID == 0 {
		return 0, fmt.Errorf("%s: current process %d missing from process snapshot: %w", taskParentUnavailable, os.Getpid(), err)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, parentPID)
	if err != nil {
		return 0, fmt.Errorf("%s: open parent process %d: %w", taskParentUnavailable, parentPID, err)
	}
	parent, self, err := collectTaskParentFacts(handle, parentPID)
	if err == nil {
		var conhostDir string
		if conhostDir, err = windows.GetSystemDirectory(); err == nil {
			err = verifyTaskParentFacts(parent, self, filepath.Join(conhostDir, "conhost.exe"))
		} else {
			err = fmt.Errorf("%s: resolve system directory: %w", taskParentUnavailable, err)
		}
	}
	if err != nil {
		if closeErr := windows.CloseHandle(handle); closeErr != nil {
			err = fmt.Errorf("%w (close parent process handle: %v)", err, closeErr)
		}
		return 0, err
	}
	return handle, nil
}

// collectTaskParentFacts 读父进程映像/创建时刻与两侧会话；句柄只读不关。
func collectTaskParentFacts(parentHandle windows.Handle, parentPID uint32) (parent, self taskParentFacts, err error) {
	parent.PID = parentPID
	buf := make([]uint16, windows.MAX_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(parentHandle, 0, &buf[0], &n); err != nil {
		return parent, self, fmt.Errorf("%s: query parent process %d image: %w", taskParentUnavailable, parentPID, err)
	}
	parent.Image = windows.UTF16ToString(buf[:n])
	var times [4]windows.Filetime
	if err := windows.GetProcessTimes(parentHandle, &times[0], &times[1], &times[2], &times[3]); err != nil {
		return parent, self, fmt.Errorf("%s: query parent process %d creation time: %w", taskParentUnavailable, parentPID, err)
	}
	parent.Created = time.Unix(0, times[0].Nanoseconds())
	if err := windows.ProcessIdToSessionId(parentPID, &parent.Session); err != nil {
		return parent, self, fmt.Errorf("%s: query parent process %d session: %w", taskParentUnavailable, parentPID, err)
	}
	selfPID := uint32(os.Getpid())
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &times[0], &times[1], &times[2], &times[3]); err != nil {
		return parent, self, fmt.Errorf("%s: query current process creation time: %w", taskParentUnavailable, err)
	}
	self.Created = time.Unix(0, times[0].Nanoseconds())
	if err := windows.ProcessIdToSessionId(selfPID, &self.Session); err != nil {
		return parent, self, fmt.Errorf("%s: query current process session: %w", taskParentUnavailable, err)
	}
	return parent, self, nil
}

// verifyTaskParentFacts 纯判定：只认「早于本进程创建、系统目录 conhost.exe、
// 同一会话」的父进程，不满足即拒绝上线。
func verifyTaskParentFacts(parent, self taskParentFacts, conhostPath string) error {
	if !parent.Created.Before(self.Created) {
		return fmt.Errorf("%s: parent process %d created at %v is not older than current process; parent PID likely reused", taskParentUnavailable, parent.PID, parent.Created)
	}
	if !strings.EqualFold(parent.Image, conhostPath) {
		return fmt.Errorf("%s: parent process %d image is %q, want %q", taskParentUnavailable, parent.PID, parent.Image, conhostPath)
	}
	if parent.Session != self.Session {
		return fmt.Errorf("%s: parent process %d session %d differs from current session %d", taskParentUnavailable, parent.PID, parent.Session, self.Session)
	}
	return nil
}
