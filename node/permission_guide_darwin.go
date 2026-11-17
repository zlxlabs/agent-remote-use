//go:build darwin

package node

import (
	"context"
	"runtime"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// maybeStartPermissionGuide 满足条件（darwin、Aqua 会话、配置了 desktop_bin）
// 时启动授权引导协程；条件不满足或 agent-desktop 不可解析时不启动、无副作用。
func (n *Node) maybeStartPermissionGuide(ctx context.Context) {
	if !shouldRunPermissionGuide(runtime.GOOS, n.cfg.DesktopBin, n.cfg.DataDir, currentSessionState) {
		return
	}
	bin, err := desktop.New(desktop.Config{Bin: n.cfg.DesktopBin}).ResolveBin()
	if err != nil {
		proto.Log("-", "-", n.cfg.Device, "permission-guide-bin-unavailable "+err.Error())
		return
	}
	go runPermissionGuide(ctx, permissionGuideDeps{
		dataDir:    n.cfg.DataDir,
		run:        func(argv []string) ([]byte, int, error) { return execPermissionCmd(ctx, bin, argv) },
		open:       func(argv []string) (int, error) { return execOpenCmd(ctx, argv) },
		executable: resolveNodeExecutable,
		now:        n.now,
		sleep:      time.Sleep,
		interval:   permissionGuidePollInterval,
		deadline:   permissionGuidePollDeadline,
		log:        func(msg string) { proto.Log("-", "-", n.cfg.Device, msg) },
	})
}
