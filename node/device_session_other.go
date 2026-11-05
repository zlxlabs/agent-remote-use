//go:build !windows

package node

func currentSessionID() (uint32, error) {
	return 1, nil
}
