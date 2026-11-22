package node

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
)

// Windows 安装身份解析（R3-B）：句柄最终路径消除大小写拼写与目录别名，
// 多硬链接拒绝，保留真实大小写派生命名。失败可见性 windows-install-identity-invalid。
//
// 生产调用者必须先过 ResolveWindowsInstallIdentity 再派生任务名/取锁；
// Linux 测试经 windowsInstallIdentityResolver 注入模拟真实路径。

// windowsInstallIdentityResolver 是可注入的真实路径解析器：测试注入假实现
// 模拟 GetFinalPathNameByHandle 的归一/别名/硬链接行为；nil 用平台默认。
var windowsInstallIdentityResolver func(string) (string, error)

// ResolveWindowsInstallIdentity 把任意拼写的安装路径解析为规范身份：已存在
// 的 config/exe/目录打开句柄取最终路径；config 不存在时规范化父目录并拼
// 基名。其他前缀、API 错误、无法确定身份一律 windows-install-identity-invalid
// fail loud，不回退原输入。非 Windows 无注入时走纯字符串规范化（行为不变）。
func ResolveWindowsInstallIdentity(p string) (string, error) {
	if windowsInstallIdentityResolver != nil {
		canon, err := windowsInstallIdentityResolver(p)
		if err != nil {
			return "", err
		}
		if _, err := normalizeWindowsConfigPath(canon); err != nil {
			return "", fmt.Errorf("windows-install-identity-invalid: resolver returned a non-canonical path %q: %w", canon, err)
		}
		return canon, nil
	}
	if runtime.GOOS == "windows" {
		return resolveWindowsIdentityOS(p)
	}
	return normalizeWindowsConfigPath(p)
}

// RequireWindowsIdentityFixedPoint 对反解路径（任务 XML 里的 --config、
// ArUPath、Command）先规范化，再要求“原串 == 规范串”不动点；别名拼写
// 不静默接受为另一身份，一律 windows-install-identity-invalid fail loud。
func RequireWindowsIdentityFixedPoint(raw string) (string, error) {
	normRaw, err := normalizeWindowsConfigPath(raw)
	if err != nil {
		return "", err
	}
	canon, err := ResolveWindowsInstallIdentity(raw)
	if err != nil {
		return "", err
	}
	if normRaw != canon {
		return "", fmt.Errorf("windows-install-identity-invalid: aliased install path %q canonicalizes to %q; refusing to accept it as another spelling", raw, canon)
	}
	return canon, nil
}

// stripWindowsFinalPrefix 剥句柄最终路径前缀：只接受 `\\?\C:\...` 与
// `\\?\UNC\server\share\...`；其他前缀（卷 GUID、设备路径等）一律拒绝。
func stripWindowsFinalPrefix(final string) (string, error) {
	const uncPrefix = `\\?\UNC\`
	const drivePrefix = `\\?\`
	if strings.HasPrefix(final, uncPrefix) {
		rest := strings.TrimPrefix(final, uncPrefix)
		if rest == "" {
			return "", fmt.Errorf("windows-install-identity-invalid: empty UNC final path %q", final)
		}
		return `\\` + rest, nil
	}
	if strings.HasPrefix(final, drivePrefix) {
		rest := strings.TrimPrefix(final, drivePrefix)
		if len(rest) < 3 || rest[1] != ':' || (rest[2] != '\\' && rest[2] != '/') {
			return "", fmt.Errorf("windows-install-identity-invalid: unsupported final path prefix %q", final)
		}
		return rest, nil
	}
	return "", fmt.Errorf("windows-install-identity-invalid: unsupported final path prefix %q", final)
}

// canonicalizeStrippedFinal 对剥前缀后的最终路径做纯字符串规范化（保留大小写）。
func canonicalizeStrippedFinal(stripped string) (string, error) {
	return normalizeWindowsConfigPath(stripped)
}

// resolveParentForMissing 是 config 不存在时的父目录回落：父必须存在且
// 自身可确定身份，拼回基名后整体再过一次纯字符串校验。
func resolveParentForMissing(p string) (parentCanon, base string, err error) {
	dir := filepath.Dir(p)
	base = filepath.Base(p)
	if dir == "" || dir == "." || base == "" {
		return "", "", fmt.Errorf("windows-install-identity-invalid: cannot derive parent identity for %q", p)
	}
	parentCanon, err = ResolveWindowsInstallIdentity(dir)
	if err != nil {
		return "", "", err
	}
	joined := parentCanon + `\` + base
	if _, err := normalizeWindowsConfigPath(joined); err != nil {
		return "", "", fmt.Errorf("windows-install-identity-invalid: joined parent identity %q: %w", joined, err)
	}
	return parentCanon, base, nil
}
