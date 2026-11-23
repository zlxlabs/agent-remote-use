//go:build !windows

package node

// resolveWindowsIdentityOS 在非 Windows 上走纯字符串规范化：生产行为不变，
// Linux 测试经 windowsInstallIdentityResolver 注入模拟真实路径。
func resolveWindowsIdentityOS(p string) (string, error) {
	return normalizeWindowsConfigPath(p)
}
