//go:build darwin

package node

import (
	"os/exec"
	"strings"
)

// currentSessionState：macOS 用 launchctl managername 区分 GUI 会话（Aqua）
// 与 SSH/launchd 系统域（System）。这条链依赖未写进文档的系统行为，
// 真机验证归 E-T5；失败按无法确认处理（判不可用），不猜状态。
func currentSessionState() (sessionState, error) {
	out, err := exec.Command("launchctl", "managername").Output()
	if err != nil {
		return sessionState{}, err
	}
	// macOS 没有数值会话 ID，报告沿用骨架占位 1。
	return sessionState{ID: 1, Interactive: strings.TrimSpace(string(out)) == "Aqua"}, nil
}
