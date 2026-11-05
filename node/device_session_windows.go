//go:build windows

package node

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

var (
	procProcessIdToSessionId = syscall.NewLazyDLL("kernel32.dll").NewProc("ProcessIdToSessionId")
	procWTSQuerySessionInfo  = syscall.NewLazyDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")
	procWTSFreeMemory        = syscall.NewLazyDLL("wtsapi32.dll").NewProc("WTSFreeMemory")
)

// WTS_INFO_CLASS 的 WTSConnectState / WTS_CONNECTSTATE_CLASS 的 WTSActive。
const (
	wtsConnectStateClass = 8
	wtsActive            = 0
)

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

// currentSessionState：交互 = 非 Session 0 且 WTS 连接状态是 Active。
// 查询失败按无法确认处理（判不可用），不猜状态。
func currentSessionState() (sessionState, error) {
	sid, err := currentSessionID()
	if err != nil {
		return sessionState{}, err
	}
	var buf *uint16
	var retLen uint32
	r1, _, callErr := procWTSQuerySessionInfo.Call(
		0, // WTS_CURRENT_SERVER_HANDLE
		uintptr(sid),
		wtsConnectStateClass,
		uintptr(unsafe.Pointer(&buf)),
		uintptr(unsafe.Pointer(&retLen)),
	)
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return sessionState{}, callErr
		}
		return sessionState{}, syscall.EINVAL
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(buf)))
	if retLen < 4 {
		return sessionState{}, errors.New("wts connect state: short read")
	}
	state := *(*uint32)(unsafe.Pointer(buf))
	return sessionState{ID: sid, Interactive: sid != 0 && state == wtsActive}, nil
}
