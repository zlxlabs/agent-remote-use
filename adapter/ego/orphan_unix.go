//go:build !windows

package ego

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func recoverOrphanProcess(dir string) error {
	pidPath := dir + string(os.PathSeparator) + "aru-ego.pid"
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
	if err != nil || !strings.Contains(string(cmdline), dir) {
		return fmt.Errorf("ego pid %d command line does not identify profile directory", pid)
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		live, err := processGroupHasLiveMembers(pid)
		if err != nil {
			return err
		}
		if !live {
			return os.Remove(pidPath)
		}
		if !time.Now().Before(deadline) {
			return errors.New("timed out waiting for orphan ego process group")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func processGroupHasLiveMembers(pgid int) (bool, error) {
	out, err := exec.Command("ps", "-axo", "pgid=,stat=").Output()
	if err != nil {
		return false, fmt.Errorf("inspect orphan process group: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		group, err := strconv.Atoi(fields[0])
		if err != nil {
			return false, errors.New("inspect orphan process group: invalid ps output")
		}
		if group == pgid && !strings.HasPrefix(fields[1], "Z") {
			return true, nil
		}
	}
	return false, nil
}
