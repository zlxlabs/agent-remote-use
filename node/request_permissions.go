package node

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
)

// RequestPermissions 由 aru 进程直接启动 agent-desktop permissions --request，
// 把上游 JSON 原样打到 stdout，退出码透传。TCC responsible 因此是 aru。
func RequestPermissions(dataDir string) int {
	cfgPath := filepath.Join(dataDir, NodeConfigFilename)
	cfg, err := ReadNodeConfig(cfgPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	configuredBin, source := "", "sibling"
	if cfg != nil && cfg.DesktopBin != "" {
		configuredBin, source = cfg.DesktopBin, "node.json"
	}
	a := desktop.New(desktop.Config{Bin: configuredBin})
	bin, err := a.ResolveBin()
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
