//go:build !linux

package node

import "os/exec"

func setPgidAttr(*exec.Cmd) any { return nil }
