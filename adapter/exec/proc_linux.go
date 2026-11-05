//go:build linux

package exec

import (
	"fmt"
	"os"
	"strings"
)

// procStartTime 返回 PID 的进程启动时间（/proc/<pid>/stat 第 22 字段）。
// 与 node/reclaim_proc_linux.go 的解析保持同一协议；这里复制是因为适配器包
// 不能 import 节点包（node 依赖 adapter/exec，反向 import 会成环）。
func procStartTime(pid int) (string, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", false
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 > len(s) {
		return "", false
	}
	fields := strings.Fields(s[i+2:])
	if len(fields) < 20 {
		return "", false
	}
	return fields[19], true
}
