//go:build !windows

package exec

import (
	"encoding/json"
	"os"
	"os/exec"
	"syscall"
)

// procStarter 在 POSIX 上用独立进程组承载进程树：Setpgid 让子进程成为新
// 进程组 leader（pgid 即主 PID），终止对整个进程组发 SIGKILL。
// Linux 上另写 lease.json（PID + 启动时间），节点重启后回收凭它终止残留
// 进程且不被 PID 复用误杀（反例 18）。
type procStarter struct {
	pid int
}

func newProcStarter() (*procStarter, error) { return &procStarter{}, nil }

func (p *procStarter) beforeStart(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

func (p *procStarter) afterStart(cmd *exec.Cmd) error {
	p.pid = cmd.Process.Pid
	return nil
}

func (p *procStarter) terminate() error {
	if p.pid <= 0 {
		return nil
	}
	return syscall.Kill(-p.pid, syscall.SIGKILL)
}

func (p *procStarter) release() {}

// signalOf 取进程被终止时的信号名（被 SIGKILL 终止时非空；正常退出为空）。
func (p *procStarter) signalOf(ps *os.ProcessState) string {
	ws, ok := ps.Sys().(syscall.WaitStatus)
	if !ok {
		return ""
	}
	if !ws.Signaled() {
		return ""
	}
	return ws.Signal().String()
}

func (p *procStarter) leaseProcJSON() string {
	if p.pid <= 0 {
		return ""
	}
	start, ok := procStartTime(p.pid)
	if !ok {
		return ""
	}
	b, err := json.Marshal(leaseProc{PID: p.pid, StartTime: start})
	if err != nil {
		return ""
	}
	return string(b)
}

// leaseProc 与 node/reclaim_engine.go 的 lease.json 协议对齐（pid/start_time）；
// 各自定义结构，不互相 import。
type leaseProc struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
}
