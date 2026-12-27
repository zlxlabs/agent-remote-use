package cua

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	daemonNotRunningPrefix = "Cua Driver daemon is not running on "
	healthTimeout          = 5 * time.Second
	healthPipeDrain        = 100 * time.Millisecond
)

var _ interface {
	Start() error
	Close() error
} = (*Adapter)(nil)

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

// Start checks the externally managed driver before the node sends hello.
func (a *Adapter) Start() error { return a.Health() }

// Close pairs with Start for the node lifecycle. The deployer owns CuaDriver.app;
// neither method starts or stops it.
func (a *Adapter) Close() error { return nil }

// Health checks the configured driver version and, on Darwin with the default
// socket, the daemon's Accessibility authorization. permissions status has no
// --socket option in cua-driver v0.41.2, so a custom socket must skip this probe
// rather than checking an unrelated daemon. Non-Darwin platforms have no TCC
// permission status and only use the version check. Screen Recording is ignored
// because its status can be stale.
func (a *Adapter) Health() error {
	// Both commands share one budget, including time to close inherited pipes.
	ctx, cancel := context.WithTimeout(context.Background(), a.healthTimeout-healthPipeDrain)
	defer cancel()
	probe := func(argv ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, a.cfg.Bin, argv...)
		cmd.WaitDelay = healthPipeDrain
		return a.runCommand(cmd)
	}
	out, err := probe("--version")
	if err != nil {
		return err
	}
	if !bytes.Contains(out, []byte(a.cfg.Version)) {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver version mismatch: want "+a.cfg.Version)
	}
	if a.goos != "darwin" || a.cfg.Socket != "" {
		return nil
	}

	status, err := probe("permissions", "status")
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
