//go:build windows

package node

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// resolveWindowsIdentityOS 是 Windows 真实身份解析：用句柄最终路径消除
// 大小写拼写与目录别名，拒绝多硬链接，保留真实大小写。
// 已存在 config/exe/目录打开自身；config 不存在时规范化父目录并拼基名。
func resolveWindowsIdentityOS(p string) (string, error) {
	if _, err := os.Lstat(p); err == nil {
		return resolveWindowsIdentityExisting(p)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("windows-install-identity-invalid: stat %s: %w", p, err)
	}
	parentCanon, base, err := resolveParentForMissing(p)
	if err != nil {
		return "", err
	}
	return parentCanon + `\` + base, nil
}

func resolveWindowsIdentityExisting(p string) (string, error) {
	pathPtr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", fmt.Errorf("windows-install-identity-invalid: encode path %q: %w", p, err)
	}
	handle, err := windows.CreateFile(pathPtr, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", fmt.Errorf("windows-install-identity-invalid: open %s: %w", p, err)
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return "", fmt.Errorf("windows-install-identity-invalid: inspect %s: %w", p, err)
	}
	if info.NumberOfLinks > 1 {
		return "", fmt.Errorf("windows-install-identity-invalid: %s has %d hard links; refusing aliased install identity", p, info.NumberOfLinks)
	}
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0 /* VOLUME_NAME_DOS */)
	if err != nil {
		return "", fmt.Errorf("windows-install-identity-invalid: final path of %s: %w", p, err)
	}
	if n == 0 || n >= uint32(len(buf)) {
		return "", fmt.Errorf("windows-install-identity-invalid: final path of %s has unexpected length %d", p, n)
	}
	final := windows.UTF16ToString(buf[:n])
	stripped, err := stripWindowsFinalPrefix(final)
	if err != nil {
		return "", err
	}
	return canonicalizeStrippedFinal(stripped)
}
