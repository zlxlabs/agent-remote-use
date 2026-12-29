//go:build !windows

package hostsvc

func (s NodeServices) resolveWindowsIdentityOS(p string) (string, error) {
	return NormalizeWindowsConfigPath(p)
}
