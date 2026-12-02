//go:build windows

package fs

import (
	"os"

	"golang.org/x/sys/windows"
)

// VOLUME_NAME_DOS 与 FILE_NAME_NORMALIZED 均为 0 且未在 x/sys/windows 中
// 声明；两者组合即 GetFinalPathNameByHandle 的零值 flags。
const finalPathFlags = 0

func openParentDir(dir *os.File) (*os.File, error) {
	finalPath, err := openDirFinalPath(dir)
	if err != nil {
		return nil, err
	}
	parentPath := windowsParentPath(finalPath)
	namePtr, err := windows.UTF16PtrFromString(parentPath)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(
		namePtr,
		windows.FILE_GENERIC_READ|windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), parentPath), nil
}

// openDirFinalPath 解析已打开目录句柄对应的内核规范化物理路径，
// 缓冲不足时按 GetFinalPathNameByHandle 返回的所需大小扩容重试解析。
func openDirFinalPath(dir *os.File) (string, error) {
	buf := make([]uint16, 1024)
	for {
		n, err := windows.GetFinalPathNameByHandle(
			windows.Handle(dir.Fd()), &buf[0], uint32(len(buf)), finalPathFlags,
		)
		if err != nil {
			return "", err
		}
		if n > uint32(len(buf)) {
			// x/sys/windows 的封装只在返回值为 0 时设 err；缓冲不足时
			// API 返回所需字符数（含 null 终止符）且 err 为 nil。
			buf = make([]uint16, n)
			continue
		}
		return windows.UTF16ToString(buf[:n]), nil
	}
}
