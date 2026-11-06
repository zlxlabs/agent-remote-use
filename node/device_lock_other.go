//go:build !windows && !darwin

package node

func currentLocked() (bool, error) {
	return false, nil
}
