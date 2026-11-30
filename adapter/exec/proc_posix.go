//go:build !windows

package exec

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// procStarter 在 POSIX 上用独立进程组承载进程树：Setpgid 让子进程成为新
// 进程组 leader（pgid 即主 PID），终止对整个进程组发 SIGKILL。
// Linux 的进程归属记录由 proc PID、启动时间和 boot ID 确定。
type posixProcStarter struct {
	pid int
}

func newProcStarter() (*posixProcStarter, error) { return &posixProcStarter{}, nil }

func (p *posixProcStarter) beforeStart(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

func (p *posixProcStarter) afterStart(cmd *exec.Cmd) error {
	p.pid = cmd.Process.Pid
	return nil
}

func (p *posixProcStarter) terminate() error {
	if p.pid <= 0 {
		return nil
	}
	return syscall.Kill(-p.pid, syscall.SIGKILL)
}

func (p *posixProcStarter) release() {}

func (p *posixProcStarter) cleanup() error {
	if p.pid <= 0 {
		return nil
	}
	return TerminateProcessGroup(p.pid)
}

// TerminateProcessGroup kills one process group and confirms no live member remains.
// Zombie members are ignored because they cannot execute and may be waiting for PID 1.
func TerminateProcessGroup(pgid int) error {
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		live, err := ProcessGroupHasLiveMembers(pgid)
		if err != nil {
			return err
		}
		if !live {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for process group %d to exit", pgid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ProcessGroupHasLiveMembers 不把僵尸算作仍可运行的成员。
func ProcessGroupHasLiveMembers(pgid int) (bool, error) {
	out, err := exec.Command("ps", "-axo", "pgid=,stat=").Output()
	if err != nil {
		return false, fmt.Errorf("inspect process group %d: %w", pgid, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		group, err := strconv.Atoi(fields[0])
		if err != nil {
			return false, fmt.Errorf("inspect process group: invalid ps output")
		}
		if group == pgid && !strings.HasPrefix(fields[1], "Z") {
			return true, nil
		}
	}
	return false, nil
}

func (p *posixProcStarter) retainForLease() bool { return false }

// signalOf 取进程被终止时的信号名（被 SIGKILL 终止时非空；正常退出为空）。
func (p *posixProcStarter) signalOf(ps *os.ProcessState) string {
	ws, ok := ps.Sys().(syscall.WaitStatus)
	if !ok {
		return ""
	}
	if !ws.Signaled() {
		return ""
	}
	return ws.Signal().String()
}

func (p *posixProcStarter) leaseProcJSON() string {
	if p.pid <= 0 {
		return ""
	}
	start, ok := procStartTime(p.pid)
	if !ok {
		return ""
	}
	boot, err := ProcessBootID()
	if err != nil {
		return ""
	}
	b, err := json.Marshal(leaseProc{PID: p.pid, StartTime: start, BootID: boot})
	if err != nil {
		return ""
	}
	return string(b)
}

// ProcessBootID identifies the Linux boot in which a process start tick is valid.
func ProcessBootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("empty Linux boot ID")
	}
	return id, nil
}

type leaseProc struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
	BootID    string `json:"boot_id"`
}
