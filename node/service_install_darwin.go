//go:build darwin

package node

import "fmt"

func init() {
	platformSessionKind = darwinSessionKind
}

// darwinSessionKind 判定当前是否 Aqua（图形）会话：`launchctl managername`
// 在桌面终端返回 Aqua，SSH 返回 Background。LaunchAgent 必须由 Aqua 会话
// 内的进程 bootstrap，SSH 下装了也起不来，所以明确报错而不是装一个死服务。
func darwinSessionKind(r CommandRunner) error {
	out, err := r.Run("launchctl", "managername")
	if err != nil {
		return fmt.Errorf("service-install-requires-gui-session: launchctl managername failed: %w", err)
	}
	return darwinSessionKindFromManagerName(out)
}
