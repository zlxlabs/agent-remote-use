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

// ResolveWindowsNodeConfigIdentity 在 ResolveWindowsInstallIdentity 的基础上要求
// 规范配置路径的最终文件名精确等于 node.json（按 Windows 分隔符取基名、
// 区分大小写），否则 windows-install-identity-invalid fail loud。仅用于 Windows
// join：WriteNodeConfig 固定写入 <data-dir>\node.json，非标准文件名会导致任务
// 与写盘分裂。返回值保持原 canonical。
func ResolveWindowsNodeConfigIdentity(p string) (string, error) {
	canon, err := ResolveWindowsInstallIdentity(p)
	if err != nil {
		return "", err
	}
	norm, err := normalizeWindowsConfigPath(canon)
	if err != nil {
		return "", fmt.Errorf("windows-install-identity-invalid: non-canonical config path %q: %w", canon, err)
	}
	base := norm
	if idx := strings.LastIndexByte(norm, '\\'); idx >= 0 {
		base = norm[idx+1:]
	}
	if base != NodeConfigFilename {
		return "", fmt.Errorf("windows-install-identity-invalid: resolved config path %q must end with %s", canon, NodeConfigFilename)
	}
	return canon, nil
}

// RequireWindowsIdentityFixedPoint 要求反解路径（任务 XML 里的 --config、
// ArUPath、Command）满足“原串 == 规范串”不动点；别名拼写不静默接受为另
// 一身份，一律 windows-install-identity-invalid fail loud。生产 Windows 严格
// 比较 raw 与 canonical；Linux 仅对 POSIX 宿主路径（filepath.IsAbs）保留
// 规范化后相等的模拟兼容（第二个消费者是 Linux 既有 POSIX fixture），
// Windows 风格拼写（盘符/UNC/反斜杠，含 C:/ 分隔符变体）在任何平台都走严格分支。
func RequireWindowsIdentityFixedPoint(raw string) (string, error) {
	canon, err := ResolveWindowsInstallIdentity(raw)
	if err != nil {
		return "", err
	}
	if canon == raw {
		return canon, nil
	}
	// Linux POSIX 模拟兼容：仅宿主绝对路径（如 /tmp/...）允许规范化后相等。
	// Windows 风格原串（含 C:/、重复分隔符、大小写差异、目录别名）不走该分支。
	if runtime.GOOS != "windows" && filepath.IsAbs(raw) {
		if normRaw, normErr := normalizeWindowsConfigPath(raw); normErr == nil && normRaw == canon {
			return canon, nil
		}
	}
	return "", fmt.Errorf("windows-install-identity-invalid: aliased install path %q canonicalizes to %q; refusing to accept it as another spelling", raw, canon)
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
// 自身可确定身份，拼回基名后整体再过一次纯字符串规范化（消除盘符根自带
// 尾分隔符导致的 C:\\node.json 双斜杠）并返回规范后的完整路径。
func resolveParentForMissing(p string) (string, error) {
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	if dir == "" || dir == "." || base == "" {
		return "", fmt.Errorf("windows-install-identity-invalid: cannot derive parent identity for %q", p)
	}
	parentCanon, err := ResolveWindowsInstallIdentity(dir)
	if err != nil {
		return "", err
	}
	joined := parentCanon + `\` + base
	norm, err := normalizeWindowsConfigPath(joined)
	if err != nil {
		return "", fmt.Errorf("windows-install-identity-invalid: joined parent identity %q: %w", joined, err)
	}
	return norm, nil
}
