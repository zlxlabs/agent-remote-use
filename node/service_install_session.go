package node

import (
	"fmt"
	"strings"
)

// darwinSessionKindFromManagerName 检查 launchctl managername 的 stdout。此处不加
// 构建标签，使 Linux 测试也能验证真实 producer 字节。
func darwinSessionKindFromManagerName(out []byte) error {
	manager := strings.TrimSpace(string(out))
	if manager == "Aqua" {
		return nil
	}
	return fmt.Errorf("service-install-requires-gui-session: launchd manager is %q, not the Aqua graphical session; run 'aru join' in a terminal inside the graphical session, or pass --no-service and run 'aru node run --config' manually", manager)
}
