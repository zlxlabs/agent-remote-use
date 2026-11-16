//go:build !darwin && !windows

package node

import "errors"

func init() {
	// systemd user unit 的 enable --now 语义本身就是按用户会话装服务；
	// 无 systemd user 会话时 daemon-reload 会失败并在错误里给原因。darwin
	// 流程才调用该钩子，此平台永不应触达。
	platformSessionKind = func(CommandRunner) error {
		return errors.New("session probe is darwin-only; systemd install does not call it")
	}
}
