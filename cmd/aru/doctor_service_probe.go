package main

import (
	"fmt"

	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
)

// doctorProbeService 检查服务状态。Windows 先用共享 HRESULT/归属核验确认任务，
// 再读取状态白名单；查询故障和未知状态都向 doctorServiceCheck 返回错误。
func doctorProbeService(deps doctorDeps, svc doctorServiceNames) (bool, error) {
	switch deps.goos {
	case "darwin":
		uid, err := deps.uid()
		if err != nil {
			return false, err
		}
		return hostsvc.LaunchAgentActive(deps.run, uid, svc.label), nil
	case "linux":
		return hostsvc.SystemdUserUnitActive(deps.run, svc.unit), nil
	case "windows":
		return (hostsvc.NodeServices{}).WindowsNodeTaskActive(deps.run, svc.windowsConfigPath)
	default:
		return false, fmt.Errorf("unsupported platform %s", deps.goos)
	}
}
