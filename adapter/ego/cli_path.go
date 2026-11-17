package ego

import (
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

var egoFileVersionPattern = regexp.MustCompile(`^\d+(\.\d+){3}$`)

func validateProfile(p Profile) error {
	return validateProfileForOS(p, runtime.GOOS)
}

func validateProfileForOS(p Profile, goos string) error {
	if !validName(p.Name) {
		return proto.NewError(proto.BAD_REQUEST, "invalid ego profile name")
	}
	if p.Slots != nil && (*p.Slots < 1 || *p.Slots > maxEgoSlots) {
		return proto.NewError(proto.BAD_REQUEST, "invalid ego slots")
	}
	if goos == "windows" {
		if !isAbsolutePathForOS(p.App, goos) {
			return proto.NewError(proto.BAD_REQUEST, "ego app must be an absolute path on windows")
		}
		if p.CLI != "" {
			return proto.NewError(proto.BAD_REQUEST, "on windows omit cli; it is derived from the app file version")
		}
		return nil
	}
	if !filepath.IsAbs(p.App) || !filepath.IsAbs(p.CLI) {
		return proto.NewError(proto.BAD_REQUEST, "ego app and cli must be absolute paths")
	}
	return nil
}

func (a *Adapter) cliPath() (string, error) {
	if a.cfg.GOOS() != "windows" {
		return a.cfg.Profile.CLI, nil
	}
	version, err := a.cfg.FileVersion(a.cfg.Profile.App)
	if err != nil || !egoFileVersionPattern.MatchString(version) {
		return "", proto.NewError(proto.TOOL_UNAVAILABLE, "ego executable is unavailable")
	}
	return versionedWindowsCLIPath(a.cfg.Profile.App, version), nil
}

func isAbsolutePathForOS(pathname, goos string) bool {
	if filepath.IsAbs(pathname) {
		return true
	}
	if goos != "windows" {
		return false
	}
	if len(pathname) >= 3 && isASCIIAlpha(pathname[0]) && pathname[1] == ':' && isPathSeparator(pathname[2]) {
		return true
	}
	return strings.HasPrefix(pathname, `\\`) || strings.HasPrefix(pathname, `\`) || strings.HasPrefix(pathname, "/")
}

func versionedWindowsCLIPath(app, version string) string {
	if runtime.GOOS == "windows" || !hasWindowsPathSyntax(app) {
		return filepath.Join(filepath.Dir(app), version, "ego-browser.exe")
	}
	unc := strings.HasPrefix(app, `\\`)
	windowsPath := strings.ReplaceAll(app, `\`, "/")
	joined := path.Join(path.Dir(windowsPath), version, "ego-browser.exe")
	if unc {
		joined = "/" + joined
	}
	return strings.ReplaceAll(joined, "/", `\`)
}

func hasWindowsPathSyntax(pathname string) bool {
	return strings.Contains(pathname, `\`) || (len(pathname) >= 2 && pathname[1] == ':')
}

func isASCIIAlpha(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }

func isPathSeparator(b byte) bool { return b == '/' || b == '\\' }
