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
	if !bareCommandName(name, runtime.GOOS == "windows") {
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
	var path, pathExt string
	for _, entry := range merged {
		key, value, _ := strings.Cut(entry, "=")
		if key == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			path = value
		}
		if runtime.GOOS == "windows" && strings.EqualFold(key, "PATHEXT") {
			pathExt = value
		}
	}
	names := []string{name}
	if runtime.GOOS == "windows" {
		names = windowsPathCandidates(name, pathExt)
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if !os.IsPathSeparator(dir[len(dir)-1]) {
			dir += string(os.PathSeparator)
		}
		for _, candidate := range names {
			full := dir + candidate
			resolved, err := exec.LookPath(full)
			// Windows LookPath may append a node PATHEXT suffix; accept only
			// the exact candidate selected from the child environment.
			if err == nil && (runtime.GOOS != "windows" || strings.EqualFold(resolved, full)) {
				return resolved, nil
			}
		}
	}
	return "", proto.NewError(proto.BAD_REQUEST, "exec-path-not-found")
}

func bareCommandName(name string, windows bool) bool {
	if windows {
		return !strings.ContainsAny(name, `/\`) && !(len(name) >= 2 && name[1] == ':')
	}
	return !strings.ContainsRune(name, '/')
}

func windowsPathCandidates(name, pathExt string) []string {
	if pathExt == "" {
		pathExt = ".com;.exe;.bat;.cmd"
	}
	var exts []string
	for _, ext := range strings.Split(strings.ToLower(pathExt), ";") {
		if ext == "" {
			continue
		}
		if ext[0] != '.' {
			ext = "." + ext
		}
		exts = append(exts, ext)
	}
	for _, ext := range exts {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			return []string{name}
		}
	}
	var candidates []string
	if len(exts) == 0 || strings.Contains(name, ".") {
		candidates = append(candidates, name)
	}
	for _, ext := range exts {
		candidates = append(candidates, name+ext)
	}
	return candidates
}
