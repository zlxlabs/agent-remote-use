//go:build windows

package node

import (
	"os"
	"syscall"
	"unsafe"
)

var procProcessIdToSessionId = syscall.NewLazyDLL("kernel32.dll").NewProc("ProcessIdToSessionId")

func currentSessionID() (uint32, error) {
	pid := uint32(os.Getpid())
	var sid uint32
	r1, _, err := procProcessIdToSessionId.Call(uintptr(pid), uintptr(unsafe.Pointer(&sid)))
	if r1 == 0 {
		if err != nil && err != syscall.Errno(0) {
			return 0, err
		}
		return 0, syscall.EINVAL
	}
	return sid, nil
}
