//go:build darwin

package node

import (
	"fmt"
	"os/exec"
)

func currentLocked() (bool, error) {
	output, err := exec.Command("/usr/sbin/ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		return false, fmt.Errorf("ioreg lock probe: %w", err)
	}
	return parseConsoleLocked(output)
}
