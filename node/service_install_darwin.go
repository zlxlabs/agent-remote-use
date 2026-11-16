//go:build darwin

package node

import (
	"fmt"
	"strings"
)

func init() {
	platformSessionKind = darwinSessionKind
}

// darwinSessionKind 判定当前是否 Aqua（图形）会话：`launchctl managername`
// 在 Aqua 会话返回 com.apple.launchd；SSH / login window 下是
// com.apple.systemd。LaunchAgent 必须由 Aqua 会话内的进程 bootstrap，SSH 下
// 装了也起不来，所以明确报错而不是装一个死服务。
func darwinSessionKind(r CommandRunner) error {
	out, err := r.Run("launchctl", "managername")
	if err != nil {
		return fmt.Errorf("service-install-requires-gui-session: launchctl managername failed: %w", err)
	}
	if manager := strings.TrimSpace(string(out)); manager != "com.apple.launchd" {
		return fmt.Errorf("service-install-requires-gui-session: launchd manager is %q, not the Aqua graphical session; run 'aru join' in a terminal inside the graphical session, or pass --no-service and run 'aru node run --config' manually", manager)
	}
	return nil
}
