package cua

import (
	"bytes"
	"errors"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const daemonNotRunningPrefix = "Cua Driver daemon is not running on "

var errDaemonNotRunning = errors.New("cua-driver daemon is not running")

type daemonNotRunningError struct {
	public error
}

func (e *daemonNotRunningError) Error() string { return e.public.Error() }
func (e *daemonNotRunningError) Unwrap() error { return e.public }
func (e *daemonNotRunningError) Is(target error) bool {
	return target == errDaemonNotRunning
}

func daemonNotRunningFailure() error {
	return &daemonNotRunningError{public: proto.NewError(
		proto.TOOL_UNAVAILABLE,
		"cua-driver daemon not running upstream_code=daemon_not_running",
	)}
}

// Health checks the configured driver version and, on Darwin with the default
// socket, the daemon's Accessibility authorization. permissions status has no
// --socket option in cua-driver v0.41.2, so a custom socket must skip this probe
// rather than checking an unrelated daemon. Non-Darwin platforms have no TCC
// permission status and only use the version check. Screen Recording is ignored
// because its status can be stale.
func (a *Adapter) Health() error {
	out, err := a.run(a.cfg.Bin, []string{"--version"})
	if err != nil {
		return err
	}
	if !bytes.Contains(out, []byte(a.cfg.Version)) {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver version mismatch: want "+a.cfg.Version)
	}
	if a.goos != "darwin" || a.cfg.Socket != "" {
		return nil
	}

	status, err := a.run(a.cfg.Bin, []string{"permissions", "status"})
	if err != nil {
		return err
	}
	if bytes.Contains(status, []byte("No CuaDriver daemon is running")) {
		return daemonNotRunningFailure()
	}
	for _, line := range strings.Split(string(status), "\n") {
		if !strings.HasPrefix(line, "Accessibility:") {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(line, "Accessibility:"))
		switch {
		case strings.HasPrefix(value, "❌"):
			return proto.NewError(proto.TOOL_UNAVAILABLE,
				"cua-driver accessibility not granted upstream_code=accessibility_not_granted")
		case strings.HasPrefix(value, "✅"):
			return nil
		default:
			return proto.NewError(proto.TOOL_UNAVAILABLE,
				"cua-driver accessibility status unknown upstream_code=accessibility_status_unknown")
		}
	}
	return proto.NewError(proto.TOOL_UNAVAILABLE,
		"cua-driver accessibility status missing upstream_code=accessibility_status_missing")
}
