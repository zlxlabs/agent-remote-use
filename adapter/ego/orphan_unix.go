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
	"github.com/zlxlabs/agent-remote-use/proto"
)

func recordOrphanIdentity(dir string, pid int, in Internal) error {
	start, err := processStartTime(pid)
	if err != nil {
		return processStartupError(in, pid, "process start time could not be read", err)
	}
	return labelPIDFileError(os.WriteFile(filepath.Join(dir, orphanPIDFile), []byte(fmt.Sprintf("%d %s\n", pid, start)), 0o600))
}

func recoverOrphanProcess(dir string, in Internal) error {
	pidPath := filepath.Join(dir, orphanPIDFile)
	b, err := os.ReadFile(pidPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return labelPIDFileError(err)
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
		return labelPIDFileError(os.Remove(pidPath))
	} else if err != nil {
		return processStartupError(in, pid, "orphan process liveness could not be checked", err)
	}
	if len(fields) != 2 {
		proto.Log(in.CallID, in.LeaseID, in.Device, fmt.Sprintf("ego_legacy_pid_live dispatch_id=%q pid=%d", in.DispatchID, pid))
		return errors.New("process from legacy PID record is still running; refusing to terminate without a start time")
	}
	args, err := processArgs(pid)
	if err != nil {
		return processStartupError(in, pid, "orphan process arguments could not be read", err)
	}
	if !slices.Contains(args, "--user-data-dir="+dir) {
		return processStartupError(in, pid, "orphan process arguments do not identify profile directory", nil)
	}
	start, err := processStartTime(pid)
	if err != nil {
		return processStartupError(in, pid, "orphan process start time could not be read", err)
	}
	if start != fields[1] {
		return processStartupError(in, pid, "orphan process start time does not match record", nil)
	}
	if err := exectree.TerminateProcessGroup(pid); err != nil {
		return processStartupError(in, pid, "orphan process tree termination could not be confirmed", err)
	}
	return labelPIDFileError(os.Remove(pidPath))
}

// Only the fixed reason is returned to the caller; process identifiers and
// operating-system diagnostics belong in the node log.
func processStartupError(in Internal, pid int, reason string, cause error) error {
	diagnostic := reason
	if cause != nil {
		diagnostic += ": " + cause.Error()
	}
	proto.Log(in.CallID, in.LeaseID, in.Device, fmt.Sprintf("ego_process_startup_failed dispatch_id=%q pid=%d error=%q", in.DispatchID, pid, diagnostic))
	return errors.New(reason)
}
