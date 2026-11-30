//go:build !windows

package ego

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	exectree "github.com/zlxlabs/agent-remote-use/adapter/exec"
)

func recordOrphanIdentity(dir string, pid int) error {
	start, err := processStartTime(pid)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, orphanPIDFile), []byte(fmt.Sprintf("%d %s\n", pid, start)), 0o600)
}

func recoverOrphanProcess(dir string) error {
	pidPath := filepath.Join(dir, orphanPIDFile)
	b, err := os.ReadFile(pidPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	fields := strings.Fields(string(b))
	if len(fields) < 1 || len(fields) > 2 {
		return errors.New("invalid ego pid record")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return errors.New("invalid ego pid record")
	}
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return os.Remove(pidPath)
	} else if err != nil {
		return err
	}
	if len(fields) != 2 {
		return fmt.Errorf("legacy PID file exists and PID %d is still running; no start time to verify its identity", pid)
	}
	args, err := processArgs(pid)
	if err != nil {
		return fmt.Errorf("cannot inspect ego pid %d arguments: %w", pid, err)
	}
	if !slices.Contains(args, "--user-data-dir="+dir) {
		return fmt.Errorf("ego pid %d arguments do not identify profile directory", pid)
	}
	start, err := processStartTime(pid)
	if err != nil {
		return fmt.Errorf("cannot inspect ego pid %d start time: %w", pid, err)
	}
	if start != fields[1] {
		return fmt.Errorf("ego pid %d start time does not match record", pid)
	}
	if err := exectree.TerminateProcessGroup(pid); err != nil {
		return err
	}
	return os.Remove(pidPath)
}
