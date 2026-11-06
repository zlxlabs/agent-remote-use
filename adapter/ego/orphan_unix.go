//go:build !windows

package ego

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	exectree "github.com/zlxlabs/agent-remote-use/adapter/exec"
)

func recoverOrphanProcess(dir string) error {
	pidPath := filepath.Join(dir, "aru-ego.pid")
	b, err := os.ReadFile(pidPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return errors.New("invalid ego pid record")
	}
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return os.Remove(pidPath)
	} else if err != nil {
		return err
	}
	cmdline, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return fmt.Errorf("cannot inspect ego pid %d command line: %w", pid, err)
	}
	if !strings.Contains(string(cmdline), dir) {
		return fmt.Errorf("ego pid %d command line does not identify profile directory", pid)
	}
	if err := exectree.TerminateProcessGroup(pid); err != nil {
		return err
	}
	return os.Remove(pidPath)
}
