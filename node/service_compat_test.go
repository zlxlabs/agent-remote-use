package node

import "github.com/zlxlabs/agent-remote-use/internal/hostsvc"

// The node's service and join fixtures exercise the hostsvc producer through
// the compatibility API. Use its decoders to inspect the actual emitted bytes.
const (
	nodeServiceLabel = hostsvc.NodeServiceLabel
	nodeServiceName  = hostsvc.NodeServiceName
)

type execCommandRunner = hostsvc.ExecCommandRunner

var (
	darwinSessionKindFromManagerName = hostsvc.DarwinSessionKindFromManagerName
	decodeWindowsTaskXMLText         = hostsvc.DecodeWindowsTaskXMLText
	normalizeWindowsConfigPath       = hostsvc.NormalizeWindowsConfigPath
	parseWindowsTaskAction           = hostsvc.ParseWindowsTaskAction
	parseWindowsTaskConfigPath       = hostsvc.ParseWindowsTaskConfigPath
	queryWindowsTaskDefinition       = hostsvc.QueryWindowsTaskDefinition
	windowsTaskQueryMissing          = hostsvc.WindowsTaskQueryMissing
	windowsTaskTriggersEquivalent    = hostsvc.WindowsTaskTriggersEquivalent
)

func publishWindowsNodeTask(opts ServiceInstallOptions, allowUnchanged bool, locked *WindowsTaskOwnership) (*ServiceInstallResult, hostsvc.WindowsPublishState, error) {
	return hostServices().PublishWindowsNodeTask(opts, allowUnchanged, locked)
}

func resolveParentForMissing(path string) (string, error) {
	return hostServices().ResolveParentForMissing(path)
}
