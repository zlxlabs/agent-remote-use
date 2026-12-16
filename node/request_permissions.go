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
func ResolveDesktopConfig(dataDir, bin string) (string, string, error) {
	if bin != "" {
		return bin, "argument", nil
	}
	if dataDir == "" {
		var err error
		dataDir, err = DefaultNodeDataDir()
		if err != nil {
			return "", "", err
		}
	}
	cfg, err := ReadNodeConfig(filepath.Join(dataDir, NodeConfigFilename))
	if errors.Is(err, os.ErrNotExist) {
		return "", "sibling", nil
	}
	if err != nil {
		return "", "", err
	}
	if cfg.DesktopBin != "" {
		return cfg.DesktopBin, "node.json", nil
	}
	return "", "sibling", nil
}

// RequestPermissions 由 aru 进程直接启动 agent-desktop permissions --request，
// 把上游 JSON 原样打到 stdout，退出码透传。TCC responsible 因此是 aru。
func RequestPermissions(dataDir string) int {
	bin, source, err := ResolveDesktopConfig(dataDir, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	a := desktop.New(desktop.Config{Bin: bin})
	bin, err = a.ResolveBin()
	fmt.Fprintf(os.Stderr, "desktop_path=%s desktop_source=%s\n", bin, source)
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
