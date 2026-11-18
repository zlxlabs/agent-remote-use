//go:build !windows

package node

func currentWindowsBuild() uint32 {
	return 0
}
