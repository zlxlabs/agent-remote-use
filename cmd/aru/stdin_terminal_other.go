//go:build !windows

package main

import (
	"os"
	"os/exec"
)

func stdinIsTerminal() bool {
	cmd := exec.Command("stty", "-g")
	cmd.Stdin = os.Stdin
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run() == nil
}
