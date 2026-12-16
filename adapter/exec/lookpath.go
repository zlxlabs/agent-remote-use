package exec

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// callerPathCommand 仅在调用方显式提供 PATH 且命令为裸名时解析路径。
func callerPathCommand(name string, env map[string]string, merged []string) (string, error) {
	if strings.ContainsRune(name, os.PathSeparator) || (runtime.GOOS == "windows" && strings.ContainsRune(name, '/')) {
		return name, nil
	}
	provided := false
	for key := range env {
		if key == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			provided = true
			break
		}
	}
	if !provided {
		return name, nil
	}
	// 与 os/exec 的 Windows 环境去重一致：同名键最后一项生效。
	var path string
	for _, entry := range merged {
		key, value, _ := strings.Cut(entry, "=")
		if key == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			path = value
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if resolved, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return resolved, nil
		}
	}
	return "", proto.NewError(proto.BAD_REQUEST, "exec-path-not-found")
}
