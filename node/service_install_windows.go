//go:build windows

package node

import "errors"

func init() {
	// 计划任务定义里的 LogonTrigger + InteractiveToken 已保证服务只在交互
	// 会话以当前用户运行；join 时不需要额外会话探测（Session 0 / ARM64
	// 自检属后续卡）。darwin 流程才调用该钩子，此平台永不应触达。
	platformSessionKind = func(CommandRunner) error {
		return errors.New("session probe is darwin-only; windows install does not call it")
	}
}
