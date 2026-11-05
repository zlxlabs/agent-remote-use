//go:build linux

package node

import (
	"fmt"
	"os"
	"strings"
	"syscall"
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

// killProcessGroup 终止进程组（exec 适配器以 Setsid 启动，pgid 即主 PID）。
func killProcessGroup(pid int) error {
	return syscall.Kill(-pid, syscall.SIGKILL)
}
