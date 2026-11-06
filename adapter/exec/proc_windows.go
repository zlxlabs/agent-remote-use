//go:build windows

package exec

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procStarter 在 Windows 上用 Job Object 承载进程树：kill-on-close 保证节点
// 进程死亡时 exec 进程树一并终止。回收同时等待进程句柄信号，因为
// ActiveProcesses 归零早于进程句柄释放，仍可能占用工作目录；不使用 cgo。
type windowsProcStarter struct {
	mu                   sync.Mutex
	job                  windows.Handle
	closed               bool
	retained             bool
	terminationAttempted bool
	terminationErr       error
	processHandles       []windows.Handle
}

func newProcStarter() (*windowsProcStarter, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("set job object limits: %w", err)
	}
	return &windowsProcStarter{job: job}, nil
}

func (p *windowsProcStarter) beforeStart(*exec.Cmd) error { return nil }

func (p *windowsProcStarter) afterStart(cmd *exec.Cmd) error {
	// os.Process 不暴露句柄：按 PID 打开（节点自己的子进程，权限充足）。
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return fmt.Errorf("open process for job object: %w", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return windows.AssignProcessToJobObject(p.job, h)
}

func (p *windowsProcStarter) terminate() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.terminateLocked()
}

func (p *windowsProcStarter) terminateLocked() error {
	if p.closed || p.terminationAttempted {
		return p.terminationErr
	}
	p.terminationAttempted = true
	snapshotErr := p.snapshotProcessHandlesLocked()
	if snapshotErr != nil {
		snapshotErr = fmt.Errorf("snapshot job process handles: %w", snapshotErr)
	}
	terminateErr := windows.TerminateJobObject(p.job, 1)
	if terminateErr != nil {
		terminateErr = fmt.Errorf("terminate job object: %w", terminateErr)
	}
	p.terminationErr = errors.Join(snapshotErr, terminateErr)
	return p.terminationErr
}

func (p *windowsProcStarter) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.retained {
		_ = p.closeLocked()
	}
}

func (p *windowsProcStarter) cleanup() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	terminateErr := p.terminateLocked()
	deadline := time.Now().Add(jobProcessExitTimeout)
	waitErr := waitForProcessHandles(p.processHandles, deadline)
	if waitErr == nil {
		waitErr = waitForJobProcesses(p.job, deadline)
	}
	closeErr := p.closeLocked()
	return errors.Join(terminateErr, waitErr, closeErr)
}

func (p *windowsProcStarter) closeLocked() error {
	if p.closed {
		return nil
	}
	p.closed = true
	var closeErr error
	for _, h := range p.processHandles {
		if err := windows.CloseHandle(h); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("close snapshot process handle: %w", err))
		}
	}
	p.processHandles = nil
	return errors.Join(closeErr, windows.CloseHandle(p.job))
}

func (p *windowsProcStarter) retainForLease() bool {
	p.mu.Lock()
	p.retained = true
	p.mu.Unlock()
	return true
}

const jobProcessExitTimeout = 5 * time.Second

// jobBasicAccountingInformation matches the Windows header: four LARGE_INTEGER,
// then TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses (ULONG).
type jobBasicAccountingInformation struct {
	times                                             [4]int64
	pageFaults, totalProcesses, activeProcesses, dead uint32
}

// jobBasicProcessIDList follows JOBOBJECT_BASIC_PROCESS_ID_LIST. ProcessIdList
// is ULONG_PTR[], not a fixed-width DWORD array (8-byte elements on amd64).
type jobBasicProcessIDList struct {
	NumberOfAssignedProcesses uint32
	NumberOfProcessIdsInList  uint32
	ProcessIdList             [1]uintptr
}

func (p *windowsProcStarter) snapshotProcessHandlesLocked() error {
	ids, err := queryJobProcessIDs(p.job)
	if err != nil {
		return err
	}
	for _, pid := range ids {
		h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			continue
		}
		if err != nil {
			return fmt.Errorf("open process %d for exit wait: %w", pid, err)
		}
		p.processHandles = append(p.processHandles, h)
	}
	return nil
}

func queryJobProcessIDs(job windows.Handle) ([]uintptr, error) {
	capacity := uint32(1)
	for {
		headerSize := unsafe.Offsetof(jobBasicProcessIDList{}.ProcessIdList)
		elementSize := unsafe.Sizeof(uintptr(0))
		buffer := make([]byte, int(headerSize+uintptr(capacity)*elementSize))
		info := (*jobBasicProcessIDList)(unsafe.Pointer(&buffer[0]))
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(info)), uint32(len(buffer)), nil)
		moreData := errors.Is(err, windows.ERROR_MORE_DATA)
		if err != nil && !moreData {
			return nil, fmt.Errorf("query job process IDs: %w", err)
		}
		if err == nil && info.NumberOfProcessIdsInList >= info.NumberOfAssignedProcesses &&
			info.NumberOfProcessIdsInList <= capacity {
			ids := unsafe.Slice(&info.ProcessIdList[0], int(info.NumberOfProcessIdsInList))
			return append([]uintptr(nil), ids...), nil
		}
		next := info.NumberOfAssignedProcesses
		if next < info.NumberOfProcessIdsInList {
			next = info.NumberOfProcessIdsInList
		}
		if next <= capacity {
			if capacity > ^uint32(0)/2 {
				return nil, fmt.Errorf("job process ID list exceeds uint32 capacity")
			}
			next = capacity * 2
		}
		capacity = next
	}
}

func waitForProcessHandles(handles []windows.Handle, deadline time.Time) error {
	for _, h := range handles {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timed out after %s waiting for process handles", jobProcessExitTimeout)
		}
		milliseconds := uint32(remaining / time.Millisecond)
		result, err := windows.WaitForSingleObject(h, milliseconds)
		if err != nil {
			return fmt.Errorf("wait for process handle: %w", err)
		}
		if result == uint32(windows.WAIT_TIMEOUT) {
			return fmt.Errorf("timed out after %s waiting for process handles", jobProcessExitTimeout)
		}
		if result != windows.WAIT_OBJECT_0 {
			return fmt.Errorf("unexpected process wait result %#x", result)
		}
	}
	return nil
}

func waitForJobProcesses(job windows.Handle, deadline time.Time) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadlineTimer := time.NewTimer(time.Until(deadline))
	defer deadlineTimer.Stop()
	for {
		var info jobBasicAccountingInformation
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
			return fmt.Errorf("query job object accounting: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for job processes to exit", jobProcessExitTimeout)
		}
		if info.activeProcesses == 0 {
			return nil
		}
		select {
		case <-deadlineTimer.C:
			return fmt.Errorf("timed out after %s waiting for job processes to exit", jobProcessExitTimeout)
		case <-ticker.C:
		}
	}
}

// leaseProcJSON 在 Windows 恒空：Job Object 的 kill-on-close 保证节点死亡时
// 进程树终止，回收无需 lease.json（terminateLeaseProcs 读不到该文件为 no-op）。
func (p *windowsProcStarter) leaseProcJSON() string { return "" }

func (p *windowsProcStarter) signalOf(*os.ProcessState) string { return "" }
