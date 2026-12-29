package node

import (
	"fmt"
	"io"
	"runtime"

	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
)

// joinSelfCheckDeps 是 join 兑换前平台自检的外部依赖；goos/goarch/build/session
// 全部可注入，测试不依赖真实平台。session 语义同 device_session_windows.go
// 的 currentSessionState：查询失败或 Interactive=false 都表示无法确认处于
// 交互桌面会话（isInteractiveWTSSession 只认非 Session 0 的 Active /
// Disconnected）。
type joinSelfCheckDeps struct {
	goos              string
	platform          string
	goarch            string
	noService         bool
	windowsBuild      func() uint32
	session           func() (sessionState, error)
	darwinManagerName func() ([]byte, error)
}

// runJoinSelfChecks 在兑换邀请前执行平台自检（设计要点 5，不消耗 TTL）：
// Windows 要求 build 17763（Windows 10 1809，conhost --headless 的最低版本）
// 并必须在交互桌面会话运行——Session 0（服务/计划任务上下文）或无活动桌面
// 的会话直接报错退出；Windows ARM64 明确提示未验证但不阻止（提示只打一次，
// 不改变退出码）。macOS 默认服务安装时还要求 Aqua 图形会话；--no-service 跳过。
func runJoinSelfChecks(d joinSelfCheckDeps, out io.Writer) error {
	if d.goos == "" {
		d.goos = runtime.GOOS
	}
	if d.platform == "" {
		d.platform = d.goos
	}
	if d.goarch == "" {
		d.goarch = runtime.GOARCH
	}
	if d.platform == "darwin" && !d.noService {
		managerName := d.darwinManagerName
		if managerName == nil {
			managerName = func() ([]byte, error) {
				return (hostsvc.ExecCommandRunner{}).Run("launchctl", "managername")
			}
		}
		out, err := managerName()
		if err != nil {
			return fmt.Errorf("service-install-requires-gui-session: launchctl managername failed: %w", err)
		}
		if err := hostsvc.DarwinSessionKindFromManagerName(out); err != nil {
			return err
		}
	}
	if d.goos != "windows" {
		return nil
	}
	windowsBuild := d.windowsBuild
	if windowsBuild == nil {
		windowsBuild = currentWindowsBuild
	}
	if build := windowsBuild(); build < 17763 {
		return fmt.Errorf("join-requires-windows-10-1809: requires Windows 10 1809 or higher (build 17763); detected build %d", build)
	}
	session := d.session
	if session == nil {
		session = currentSessionState
	}
	ss, err := session()
	if err != nil {
		return fmt.Errorf("join-requires-interactive-session: cannot confirm an interactive desktop session: %v", err)
	}
	if !ss.Interactive {
		return fmt.Errorf("join-requires-interactive-session: session %d is not an interactive desktop session (service/Session 0 or no active desktop); run aru join from a normal desktop session", ss.ID)
	}
	if d.goarch == "arm64" {
		joinPrintf(out, "警告：Windows ARM64 平台尚未经过真机验证；继续安装，但该设备属于未验证平台。\n")
	}
	return nil
}
