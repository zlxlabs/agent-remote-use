//go:build windows

package node

import (
	"errors"
	"syscall"
	"unsafe"
)

const wtsSessionInfoExClass = 25

func currentLocked() (bool, error) {
	sid, err := currentSessionID()
	if err != nil {
		return false, err
	}
	var buffer *byte
	var returnLength uint32
	r1, _, callErr := procWTSQuerySessionInfo.Call(
		0,
		uintptr(sid),
		wtsSessionInfoExClass,
		uintptr(unsafe.Pointer(&buffer)),
		uintptr(unsafe.Pointer(&returnLength)),
	)
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return false, callErr
		}
		return false, syscall.EINVAL
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(buffer)))
	if returnLength < 20 || buffer == nil {
		return false, errors.New("wts session info ex: short read")
	}
	raw := unsafe.Slice(buffer, int(returnLength))
	state, flags, err := parseWTSInfoEx(raw, sid)
	if err != nil {
		return false, err
	}
	return isLockedWTS(state, flags), nil
}
