//go:build windows

package exec

import (
	"fmt"
	"os"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procStarter 在 Windows 上用 Job Object 承载进程树：kill-on-close 保证节点
// 进程死亡时 exec 进程树一并终止；终止走 TerminateJobObject，不用 cgo
// （设计适配器表「终止进程树」；AGENTS：构建始终 CGO_ENABLED=0）。
type procStarter struct {
	job windows.Handle
}

func newProcStarter() (*procStarter, error) {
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
	return &procStarter{job: job}, nil
}

func (p *procStarter) beforeStart(*exec.Cmd) error { return nil }

func (p *procStarter) afterStart(cmd *exec.Cmd) error {
	// os.Process 不暴露句柄：按 PID 打开（节点自己的子进程，权限充足）。
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return fmt.Errorf("open process for job object: %w", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return windows.AssignProcessToJobObject(p.job, h)
}

func (p *procStarter) terminate() error {
	err := windows.TerminateJobObject(p.job, 1)
	_ = windows.CloseHandle(p.job)
	return err
}

func (p *procStarter) release() { _ = windows.CloseHandle(p.job) }

// leaseProcJSON 在 Windows 恒空：Job Object 的 kill-on-close 保证节点死亡时
// 进程树终止，回收无需 lease.json（terminateLeaseProcs 读不到该文件为 no-op）。
func (p *procStarter) leaseProcJSON() string { return "" }

func (p *procStarter) signalOf(*os.ProcessState) string { return "" }
