//go:build darwin

package node

import (
	"context"
	"errors"
	"runtime"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// maybeStartPermissionGuide 仅启动纯观察；条件不满足或 agent-desktop 不可解析时
// 不启动。自动请求由首次 hello_ok 的 maybeRequestPermissionGuide 触发。
func (n *Node) maybeStartPermissionGuide(ctx context.Context) {
	if !shouldRunPermissionGuide(runtime.GOOS, n.cfg.DesktopBin, n.cfg.DataDir, currentSessionState) {
		return
	}
	n.permissionGuideProgress.observationMu.Lock()
	n.permissionGuideProgress.observing = true
	n.permissionGuideProgress.observationErr = errors.New("permission observation not yet completed")
	n.permissionGuideProgress.observationMu.Unlock()
	bin, err := desktop.New(desktop.Config{Bin: n.cfg.DesktopBin}).ResolveBin()
	if err != nil {
		n.permissionGuideProgress.observationMu.Lock()
		n.permissionGuideProgress.observationErr = err
		n.permissionGuideProgress.observationMu.Unlock()
		proto.Log("-", "-", n.cfg.Device, "permission-guide-bin-unavailable "+err.Error())
		return
	}
	go runPermissionGuide(ctx, n.permissionGuideDeps(ctx, bin))
}

func (n *Node) maybeRequestPermissionGuide(ctx context.Context) {
	bin, ok := n.permissionGuideBin()
	if !ok {
		return
	}
	go runPermissionRequest(ctx, n.permissionGuideDeps(ctx, bin))
}

func (n *Node) permissionGuideBin() (string, bool) {
	if !shouldRunPermissionGuide(runtime.GOOS, n.cfg.DesktopBin, n.cfg.DataDir, currentSessionState) {
		return "", false
	}
	bin, err := desktop.New(desktop.Config{Bin: n.cfg.DesktopBin}).ResolveBin()
	if err != nil {
		proto.Log("-", "-", n.cfg.Device, "permission-guide-bin-unavailable "+err.Error())
		return "", false
	}
	return bin, true
}

func (n *Node) permissionGuideDeps(ctx context.Context, bin string) permissionGuideDeps {
	return permissionGuideDeps{
		dataDir:     n.cfg.DataDir,
		run:         func(argv []string) ([]byte, int, error) { return execPermissionCmd(ctx, bin, argv) },
		open:        func(argv []string) (int, error) { return execOpenCmd(ctx, argv) },
		executable:  resolveNodeExecutable,
		fingerprint: nodeFileFingerprint,
		stateMu:     &n.permissionGuideMu,
		progress:    &n.permissionGuideProgress,
		now:         n.now,
		sleep:       time.Sleep,
		log:         func(msg string) { proto.Log("-", "-", n.cfg.Device, msg) },
	}
}
