//go:build windows

package node

import "golang.org/x/sys/windows"

func currentWindowsBuild() uint32 {
	return windows.RtlGetVersion().BuildNumber
}
