package node

import (
	"fmt"
	"strings"

	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
)

func ResolveWindowsInstallIdentity(p string) (string, error) {
	return hostServices().ResolveWindowsInstallIdentity(p)
}

func RequireWindowsIdentityFixedPoint(p string) (string, error) {
	return hostServices().RequireWindowsIdentityFixedPoint(p)
}

// ResolveWindowsNodeConfigIdentity checks the canonical filename before join
// locks the install directory. WriteNodeConfig always writes NodeConfigFilename.
func ResolveWindowsNodeConfigIdentity(p string) (string, error) {
	canon, err := ResolveWindowsInstallIdentity(p)
	if err != nil {
		return "", err
	}
	norm, err := hostsvc.NormalizeWindowsConfigPath(canon)
	if err != nil {
		return "", fmt.Errorf("windows-install-identity-invalid: non-canonical config path %q: %w", canon, err)
	}
	base := norm
	if idx := strings.LastIndexByte(norm, '\\'); idx >= 0 {
		base = norm[idx+1:]
	}
	if base != NodeConfigFilename {
		return "", fmt.Errorf("windows-install-identity-invalid: resolved config path %q must end with %s", canon, NodeConfigFilename)
	}
	return canon, nil
}
