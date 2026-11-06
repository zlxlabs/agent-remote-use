//go:build windows

package exec

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procStarter 在 Windows 上用 Job Object 承载进程树：kill-on-close 保证节点
// 进程死亡时 exec 进程树一并终止；终止走 TerminateJobObject，不用 cgo
// （设计适配器表「终止进程树」；AGENTS：构建始终 CGO_ENABLED=0）。
type windowsProcStarter struct {
	mu                   sync.Mutex
	job                  windows.Handle
	closed               bool
	retained             bool
	terminationAttempted bool
	terminationErr       error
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
	p.terminationErr = windows.TerminateJobObject(p.job, 1)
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
	if err := p.terminateLocked(); err != nil {
		_ = p.closeLocked()
		return fmt.Errorf("terminate job object: %w", err)
	}
	waitErr := waitForJobProcesses(p.job)
	closeErr := p.closeLocked()
	if waitErr != nil {
		return waitErr
	}
	return closeErr
}

func (p *windowsProcStarter) closeLocked() error {
	if p.closed {
		return nil
	}
	p.closed = true
	return windows.CloseHandle(p.job)
}

func (p *windowsProcStarter) retainForLease() bool {
	p.mu.Lock()
	p.retained = true
	p.mu.Unlock()
	return true
}

const jobProcessExitTimeout = 5 * time.Second

type jobBasicAccountingInformation struct {
	times                                             [4]int64
	pageFaults, totalProcesses, activeProcesses, dead uint32
}

func waitForJobProcesses(job windows.Handle) error {
	timer := time.NewTimer(jobProcessExitTimeout)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var info jobBasicAccountingInformation
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
			return fmt.Errorf("query job object accounting: %w", err)
		}
		if info.activeProcesses == 0 {
			return nil
		}
		select {
		case <-timer.C:
			return fmt.Errorf("timed out after %s waiting for job processes to exit", jobProcessExitTimeout)
		case <-ticker.C:
		}
	}
}

// leaseProcJSON 在 Windows 恒空：Job Object 的 kill-on-close 保证节点死亡时
// 进程树终止，回收无需 lease.json（terminateLeaseProcs 读不到该文件为 no-op）。
func (p *windowsProcStarter) leaseProcJSON() string { return "" }

func (p *windowsProcStarter) signalOf(*os.ProcessState) string { return "" }
