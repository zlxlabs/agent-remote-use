//go:build !linux

package node

import (
	"os/exec"
	"syscall"
)

func setPgidAttr(*exec.Cmd) *syscall.SysProcAttr { return nil }
