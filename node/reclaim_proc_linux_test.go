//go:build linux

package node

import (
	"os/exec"
	"syscall"
)

// setPgidAttr 让子进程独立进程组（模拟 exec 适配器的 Setsid 启动），
// 供回收终止进程组的测试验证。
func setPgidAttr(cmd *exec.Cmd) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
