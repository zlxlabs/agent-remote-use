//go:build linux

package node

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/zlxlabs/agent-remote-use/adapter/exec"
)

// procStartTime 返回 PID 的进程启动时间（/proc/<pid>/stat 第 22 字段）。
// running=false 表示 PID 不存在（进程已退出）；ok=false 表示无法确认归属。
func procStartTime(pid int) (start string, running, ok bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, true
		}
		return "", false, false
	}
	s := string(b)
	// comm 可含空格与括号，从最后一个右括号之后取字段；
	// 其后第一个字段是 state（第 3 字段），starttime 是第 22 字段，即偏移 19。
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 > len(s) {
		return "", false, false
	}
	fields := strings.Fields(s[i+2:])
	if len(fields) < 20 {
		return "", false, false
	}
	return fields[19], true, true
}

func terminateOwnedProcessGroup(lp leaseProc) error {
	if lp.BootID != "" {
		boot, err := exec.ProcessBootID()
		if err != nil {
			return err
		}
		if lp.BootID != boot {
			return fmt.Errorf("cannot confirm ownership of pid %d (boot ID mismatch)", lp.PID)
		}
	}
	start, running, ok := procStartTime(lp.PID)
	if !ok {
		return fmt.Errorf("cannot confirm ownership of pid %d", lp.PID)
	}
	if !running {
		if err := syscall.Kill(-lp.PID, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		} else if err != nil {
			return err
		}
		live, err := exec.ProcessGroupHasLiveMembers(lp.PID)
		if err != nil {
			return err
		}
		if live {
			return fmt.Errorf("cannot confirm ownership of live process group %d without leader", lp.PID)
		}
		return nil
	}
	if start != lp.StartTime {
		return fmt.Errorf("pid %d reused (start time mismatch)", lp.PID)
	}
	pgid, err := syscall.Getpgid(lp.PID)
	if err != nil {
		return err
	}
	if pgid != lp.PID {
		return fmt.Errorf("pid %d is not the recorded group leader", lp.PID)
	}
	return killProcessGroup(pgid)
}

func killProcessGroup(pid int) error { return exec.TerminateProcessGroup(pid) }
