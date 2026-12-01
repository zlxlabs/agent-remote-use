package exec

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The kernel reports a child's exit status in the siginfo that waitid fills:
// si_code sits at offset 8 and si_status at offset 24. x/sys/unix exposes
// only the generic header, so the status field is read at the kernel's offset
// inside the same buffer.
const siginfoStatusOffset = 24

// waitid child status codes (kernel: include/linux/wait.h).
const (
	cldExited = 1
	cldKilled = 2
	cldDumped = 3
)

// The decode reads the kernel's siginfo layout: the buffer must be large enough.
const _ = uint(unsafe.Sizeof(unix.Siginfo{}) - (siginfoStatusOffset + 4))

// observeExit waits for the leader to exit and records its status without
// reaping it. The zombie keeps the process group number reserved, so the
// members that survive the call stay verifiable until the lease ends.
func (p *posixProcStarter) observeExit() error {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, p.pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			// EINTR 只是信号打断等待，不是重发调用。
			continue
		}
		if err != nil {
			return fmt.Errorf("observe exec leader exit: %w", err)
		}
		break
	}
	status := childStatus(&info)
	p.mu.Lock()
	defer p.mu.Unlock()
	switch info.Code {
	case cldExited:
		if status < 0 || status > 255 {
			return fmt.Errorf("invalid child exit status %d", status)
		}
		p.exitCode, p.signal = int(status), ""
	case cldKilled, cldDumped:
		if status <= 0 || status > 64 {
			return fmt.Errorf("invalid child signal %d", status)
		}
		p.exitCode, p.signal = -1, unix.Signal(status).String()
	default:
		return fmt.Errorf("unexpected child status code %d", info.Code)
	}
	return nil
}

// childStatus reads si_status from the kernel's siginfo buffer.
func childStatus(info *unix.Siginfo) int32 {
	raw := (*[unsafe.Sizeof(unix.Siginfo{})]byte)(unsafe.Pointer(info))
	return int32(binary.NativeEndian.Uint32(raw[siginfoStatusOffset : siginfoStatusOffset+4]))
}

// status returns the observed exit code and signal name of the leader.
func (p *posixProcStarter) status() (int, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitCode, p.signal
}

// settle finalizes a finished call. An empty group drops the process record
// and releases the leader; a group with live members keeps both so the lease
// reclaim can terminate the members through their own handles.
func (p *posixProcStarter) settle(procPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), processExitTimeout)
	defer cancel()
	live, err := groupHasLiveMembers(ctx, p.pid)
	if err != nil {
		return err
	}
	if live {
		// The group still has members: keep the leader and the record so the
		// lease reclaim can terminate them through their own handles.
		return nil
	}
	if err := removeLeaseProc(procPath); err != nil {
		return err
	}
	return p.closeOut()
}

// closeOut reaps the unreaped leader. Until this point the zombie keeps the
// process group number reserved against reuse.
func (p *posixProcStarter) closeOut() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return nil
	}
	var status unix.WaitStatus
	if _, err := unix.Wait4(p.pid, &status, 0, nil); err != nil {
		return fmt.Errorf("reap exec leader %d: %w", p.pid, err)
	}
	p.released = true
	if p.leader != nil {
		_ = p.leader.Close()
		_ = p.identity.Close()
		p.leader, p.identity = nil, nil
	}
	return nil
}

// groupHasLiveMembers 报告进程组里是否还有能运行的成员。调用结束的常态路径
// 每次都要判定一次：它直接读 /proc，不为每次调用多起一个 ps 进程，也不
// 额外依赖外部命令。读不到的条目（进程已消失）不算成员。
func groupHasLiveMembers(ctx context.Context, pgid int) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		stat, err := readProcStat(pid)
		if procStatGone(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if stat.group == pgid && stat.state != "Z" {
			return true, nil
		}
	}
	return false, nil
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
