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

func (p *procStarter) afterStart(cmd *exec.Cmd) error {
	return windows.AssignProcessToJobObject(p.job, windows.Handle(cmd.Process.Handle))
}

func (p *procStarter) terminate() error {
	err := windows.TerminateJobObject(p.job, 1)
	_ = windows.CloseHandle(p.job)
	return err
}

func (p *procStarter) release() { _ = windows.CloseHandle(p.job) }

func (p *procStarter) signalOf(*os.ProcessState) string { return "" }
