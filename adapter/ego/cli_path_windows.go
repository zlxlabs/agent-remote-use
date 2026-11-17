//go:build windows

package ego

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

func readFileVersion(filename string) (string, error) {
	size, err := windows.GetFileVersionInfoSize(filename, nil)
	if err != nil {
		return "", err
	}
	if size == 0 {
		return "", fmt.Errorf("file version information is unavailable")
	}
	buffer := make([]byte, size)
	if err := windows.GetFileVersionInfo(filename, 0, size, unsafe.Pointer(&buffer[0])); err != nil {
		return "", err
	}
	var fixed *windows.VS_FIXEDFILEINFO
	var valueSize uint32
	if err := windows.VerQueryValue(unsafe.Pointer(&buffer[0]), `\`, unsafe.Pointer(&fixed), &valueSize); err != nil {
		return "", err
	}
	if fixed == nil || valueSize < uint32(unsafe.Sizeof(*fixed)) {
		return "", fmt.Errorf("file version information has no fixed version block")
	}
	return fmt.Sprintf("%d.%d.%d.%d",
		fixed.FileVersionMS>>16, fixed.FileVersionMS&0xffff,
		fixed.FileVersionLS>>16, fixed.FileVersionLS&0xffff), nil
}
