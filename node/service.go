package node

import (
	"path/filepath"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
)

// NodeTokenLeavingSuffix identifies a token sealed by leave until revocation
// finishes. Node admission and join both refuse to consume a sealed token.
const NodeTokenLeavingSuffix = ".leaving"

// Keep the existing node service API available to callers while the host
// lifecycle lives in hostsvc.
const (
	TaskRunFlag      = hostsvc.TaskRunFlag
	ServiceInstalled = hostsvc.ServiceInstalled
	ServiceReplaced  = hostsvc.ServiceReplaced
	ServiceUnchanged = hostsvc.ServiceUnchanged
)

type (
	CommandRunner           = hostsvc.CommandRunner
	ServiceSpec             = hostsvc.ServiceSpec
	ServiceInstallOptions   = hostsvc.ServiceInstallOptions
	ServiceInstallResult    = hostsvc.ServiceInstallResult
	ServiceUninstallOptions = hostsvc.ServiceUninstallOptions
	ServiceLocator          = hostsvc.ServiceLocator
	WindowsTaskOwnership    = hostsvc.WindowsTaskOwnership
)

var (
	ErrLegacyWindowsNode   = hostsvc.ErrLegacyWindowsNode
	ErrNodeServiceNotFound = hostsvc.ErrNodeServiceNotFound
)

func LaunchAgentPlist(spec ServiceSpec) ([]byte, error) { return hostsvc.LaunchAgentPlist(spec) }
func WindowsTaskXML(spec ServiceSpec) ([]byte, error)   { return hostsvc.WindowsTaskXML(spec) }
func SystemdUnit(spec ServiceSpec) ([]byte, error)      { return hostsvc.SystemdUnit(spec) }

func WindowsConhostPath(systemDir string) string { return hostsvc.WindowsConhostPath(systemDir) }
func NodeLogPaths(goos, dataDir string) (string, string) {
	return hostsvc.NodeLogPaths(goos, dataDir)
}

func InstallNodeService(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	return hostServices().InstallNodeService(opts)
}

func UninstallNodeService(opts ServiceUninstallOptions) error {
	return hostServices().UninstallNodeService(opts)
}

func InstalledNodeConfigPath(loc ServiceLocator) (string, error) {
	return hostServices().InstalledNodeConfigPath(loc, func() (string, error) {
		dir, err := DefaultNodeDataDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, NodeConfigFilename), nil
	})
}

func WindowsNodeTaskName(configPath string) (string, error) {
	return hostsvc.WindowsNodeTaskName(configPath)
}

func LegacyWindowsNodeTaskPresent(runner CommandRunner) (bool, error) {
	return hostsvc.LegacyWindowsNodeTaskPresent(runner)
}

func VerifyWindowsTaskOwnership(runner CommandRunner, configPath string) (*WindowsTaskOwnership, error) {
	return hostServices().VerifyWindowsTaskOwnership(runner, configPath)
}

func CheckWindowsTaskDefinitionAliases(dataDir, configPath string) error {
	return hostServices().CheckWindowsTaskDefinitionAliases(dataDir, configPath)
}

func InspectWindowsInstall(runner CommandRunner, dataDir, configPath string) (*WindowsTaskOwnership, error) {
	return hostServices().InspectWindowsInstall(runner, dataDir, configPath)
}

func StopAndLockWindowsNode(runner CommandRunner, configPath, dataDir string, lockAcquire func(string, time.Time) (func() error, error), deadline time.Duration) (*WindowsTaskOwnership, func() error, error) {
	return hostServices().StopAndLockWindowsNode(runner, configPath, dataDir, lockAcquire, deadline)
}

// Preserve one dependency source across the node's join and service calls, so
// lifecycle tests can simulate the same Windows identity in every phase.
var (
	windowsInstallIdentityResolver func(string) (string, error)
	currentUser                    func() (string, error)
)

func hostServices() hostsvc.NodeServices {
	return hostsvc.NodeServices{ResolveWindowsPath: windowsInstallIdentityResolver, WindowsAccount: currentUser}
}
