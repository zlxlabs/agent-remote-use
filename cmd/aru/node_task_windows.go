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
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/zlxlabs/agent-remote-use/node"
)

// Windows 计划任务启动模式（node.TaskRunFlag 注入，#303）：接管 stdout/
// stderr 追加写数据目录日志；验证真实父进程并持有句柄，父退出即取消
// Node.Run（既有关闭路径收口 closeAdapters）。不按名字探测、不强杀、不重试。

// taskParentUnavailable 是父进程身份验证失败的可见性标记：节点不上线，错误
// 原文上抛（锁定于 node_task_windows_test.go）。
const taskParentUnavailable = "task-parent-unavailable"

// taskParentFacts 聚合一个进程的身份事实；父/子两侧同型。
type taskParentFacts struct {
	PID     uint32
	Image   string
	Created time.Time
	Session uint32
}

// startTaskRun 完成任务模式的全部前置（进入网络/适配器之前）。返回的 ctx 在
// 父进程退出时被取消；watchErr 在 Node.Run 返回后调用：nil = 正常父退出，
// 非 nil = 等待/关闭异常。
func startTaskRun(dataDir string) (context.Context, func() error, error) {
	if err := redirectTaskLogs(dataDir); err != nil {
		return nil, nil, err
	}
	handle, err := openVerifiedTaskParent()
	if err != nil {
		return nil, nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		// 句柄所有权移交本 goroutine：等待期间无人关闭，wait 返回后才关闭；
		// 节点因其他原因（如配置错误）退出时不跨线程关闭，进程终止由 OS 回收。
		_, waitErr := windows.WaitForSingleObject(handle, windows.INFINITE)
		cancel()
		closeErr := windows.CloseHandle(handle)
		switch {
		case waitErr != nil:
			done <- fmt.Errorf("%s: waiting on parent process: %w", taskParentUnavailable, waitErr)
		case closeErr != nil:
			done <- fmt.Errorf("close parent process handle: %w", closeErr)
		default:
			done <- nil
		}
	}()
	return runCtx, func() error {
		select {
		case err := <-done:
			return err
		default:
			return nil
		}
	}, nil
}

// redirectTaskLogs 把本进程 stdout/stderr 追加重定向到 NodeLogPaths 的真实路
// 径（cmd /c 的 shell 重定向已从任务动作移除，节点自己接管）。三处都要换：
// SetStdHandle 换 OS 级标准句柄（Go 1.25 的 runtime.write1 每次写 fd 1/2 都
// 现调 GetStdHandle，crash 文本因此跟随；子进程继承同句柄）；os.Stdout/
// os.Stderr 换绑覆盖 Go 层 fmt；log.SetOutput 覆盖 proto.Log 用的标准 log
// （它在 init 时捕获了原 os.Stderr 的值）。文件句柄与进程同生命周期，不关
// 闭。任一打开失败即失败，节点不上线。
func redirectTaskLogs(dataDir string) error {
	if dataDir == "" {
		return errors.New("task mode requires the node data directory (pass --config)")
	}
	outLog, errLog := node.NodeLogPaths("windows", dataDir)
	out, err := os.OpenFile(outLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open node stdout log %s: %w", outLog, err)
	}
	errF, err := os.OpenFile(errLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		out.Close()
		return fmt.Errorf("open node stderr log %s: %w", errLog, err)
	}
	if err := windows.SetStdHandle(windows.STD_OUTPUT_HANDLE, windows.Handle(out.Fd())); err != nil {
		return fmt.Errorf("redirect stdout to %s: %w", outLog, err)
	}
	if err := windows.SetStdHandle(windows.STD_ERROR_HANDLE, windows.Handle(errF.Fd())); err != nil {
		return fmt.Errorf("redirect stderr to %s: %w", errLog, err)
	}
	os.Stdout = out
	os.Stderr = errF
	log.SetOutput(errF)
	return nil
}

// taskParentPID 经 Toolhelp 快照取当前进程的父 PID；快照句柄即取即关。
func taskParentPID() (uint32, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, fmt.Errorf("process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return 0, fmt.Errorf("process snapshot: %w", err)
	}
	for {
		if entry.ProcessID == uint32(os.Getpid()) {
			return entry.ParentProcessID, nil
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			return 0, fmt.Errorf("current process %d missing from process snapshot: %w", os.Getpid(), err)
		}
	}
}

// openVerifiedTaskParent 收集父子事实、纯判定、打开受限句柄（只限
// SYNCHRONIZE | PROCESS_QUERY_LIMITED_INFORMATION）。句柄所有权：失败路径
// 在本函数内关闭（failParentHandle）；成功后移交等待 goroutine，由它在
// wait 返回后关闭。
func openVerifiedTaskParent() (windows.Handle, error) {
	parentPID, err := taskParentPID()
	if err != nil {
		return 0, fmt.Errorf("%s: %w", taskParentUnavailable, err)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, parentPID)
	if err != nil {
		return 0, fmt.Errorf("%s: open parent process %d: %w", taskParentUnavailable, parentPID, err)
	}
	parent, self, err := collectTaskParentFacts(handle, parentPID)
	if err != nil {
		return 0, failParentHandle(handle, err)
	}
	conhostDir, err := windows.GetSystemDirectory()
	if err != nil {
		return 0, failParentHandle(handle, fmt.Errorf("%s: resolve system directory: %w", taskParentUnavailable, err))
	}
	if err := verifyTaskParentFacts(parent, self, filepath.Join(conhostDir, "conhost.exe")); err != nil {
		return 0, failParentHandle(handle, err)
	}
	return handle, nil
}

// failParentHandle 关闭验证失败路径上的句柄，把关闭错误并入原因。
func failParentHandle(handle windows.Handle, cause error) error {
	if err := windows.CloseHandle(handle); err != nil {
		return fmt.Errorf("%w (close parent process handle: %v)", cause, err)
	}
	return cause
}

// collectTaskParentFacts 用已打开的受限句柄读父进程映像与创建时刻，经
// ProcessIdToSessionId 读两侧会话；子进程事实取自自身。句柄只读不关（所
// 有权在 openVerifiedTaskParent）；系统目录经 GetSystemDirectory 获取，
// 不依赖 PATH。
func collectTaskParentFacts(parentHandle windows.Handle, parentPID uint32) (parent, self taskParentFacts, err error) {
	parent.PID = parentPID
	buf := make([]uint16, windows.MAX_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(parentHandle, 0, &buf[0], &n); err != nil {
		return parent, self, fmt.Errorf("%s: query parent process %d image: %w", taskParentUnavailable, parentPID, err)
	}
	parent.Image = windows.UTF16ToString(buf[:n])
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(parentHandle, &creation, &exit, &kernel, &user); err != nil {
		return parent, self, fmt.Errorf("%s: query parent process %d creation time: %w", taskParentUnavailable, parentPID, err)
	}
	parent.Created = time.Unix(0, creation.Nanoseconds())
	if err := windows.ProcessIdToSessionId(parentPID, &parent.Session); err != nil {
		return parent, self, fmt.Errorf("%s: query parent process %d session: %w", taskParentUnavailable, parentPID, err)
	}
	self.PID = uint32(os.Getpid())
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &creation, &exit, &kernel, &user); err != nil {
		return parent, self, fmt.Errorf("%s: query current process creation time: %w", taskParentUnavailable, err)
	}
	self.Created = time.Unix(0, creation.Nanoseconds())
	if err := windows.ProcessIdToSessionId(self.PID, &self.Session); err != nil {
		return parent, self, fmt.Errorf("%s: query current process session: %w", taskParentUnavailable, err)
	}
	return parent, self, nil
}

// verifyTaskParentFacts 纯判定：只认「早于本进程创建、运行系统目录
// conhost.exe、同一会话」的父进程。任何不满足（PID 复用、冒名父进程、跨
// 会话启动）都带 task-parent-unavailable 上抛，节点拒绝上线。
func verifyTaskParentFacts(parent, self taskParentFacts, conhostPath string) error {
	if parent.PID == 0 {
		return fmt.Errorf("%s: process snapshot has no parent", taskParentUnavailable)
	}
	if !parent.Created.Before(self.Created) {
		return fmt.Errorf("%s: parent process %d created at %v is not older than current process (created %v); parent PID likely reused",
			taskParentUnavailable, parent.PID, parent.Created, self.Created)
	}
	if !strings.EqualFold(parent.Image, conhostPath) {
		return fmt.Errorf("%s: parent process %d image is %q, want %q", taskParentUnavailable, parent.PID, parent.Image, conhostPath)
	}
	if parent.Session != self.Session {
		return fmt.Errorf("%s: parent process %d session %d differs from current session %d",
			taskParentUnavailable, parent.PID, parent.Session, self.Session)
	}
	return nil
}
