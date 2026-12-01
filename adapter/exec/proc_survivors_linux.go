package exec

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// waitForExit observes the leader exit without reaping it. The zombie still
// owns its PID, so termination can capture the remaining members safely before
// cmd.Wait. P_PID + WNOWAIT also works on Linux 5.3 (unlike P_PIDFD).
func (p *posixProcStarter) waitForExit() error {
	var info unix.Siginfo
	if err := unix.Waitid(unix.P_PID, p.pid, &info, unix.WEXITED|unix.WNOWAIT, nil); err != nil {
		return fmt.Errorf("observe exec leader exit: %w", err)
	}
	return nil
}

func openProcIdentity(pid int) (*os.Root, error) {
	return os.OpenRoot(fmt.Sprintf("/proc/%d", pid))
}

func readPinnedProcStat(identity *os.Root, pid int) (procStat, error) {
	b, err := identity.ReadFile("stat")
	if err != nil {
		return procStat{}, err
	}
	return parseProcStat(pid, b)
}
