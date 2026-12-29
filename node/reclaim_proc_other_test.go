//go:build !linux

package node

import (
	"fmt"
	"os/exec"
	"syscall"
)

func procStartTime(int) (string, bool, bool) { return "", false, false }

func killProcessGroup(pid int) error {
	return fmt.Errorf("cannot confirm ownership of pid %d on this platform", pid)
}

func setPgidAttr(*exec.Cmd) *syscall.SysProcAttr { return nil }
