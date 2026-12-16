package node

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
)

// ResolveDesktopConfig selects the explicit binary or the node configuration.
func ResolveDesktopConfig(dataDir, bin string) (string, error) {
	if bin != "" || dataDir == "" {
		return bin, nil
	}
	cfg, err := ReadNodeConfig(filepath.Join(dataDir, NodeConfigFilename))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return cfg.DesktopBin, nil
}

// RequestPermissions 由 aru 进程直接启动 agent-desktop permissions --request，
// 把上游 JSON 原样打到 stdout，退出码透传。TCC responsible 因此是 aru。
func RequestPermissions(dataDir string) int {
	bin, err := ResolveDesktopConfig(dataDir, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	a := desktop.New(desktop.Config{Bin: bin})
	bin, err = a.ResolveBin()
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	cmd := exec.Command(bin, "permissions", "--request")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
}
