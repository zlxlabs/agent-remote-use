package main

import (
	"fmt"
	"strings"

	"github.com/zlxlabs/agent-remote-use/node"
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
		_, err = deps.run.Run("launchctl", "print", "gui/"+uid+"/"+svc.label)
		return err == nil, nil
	case "linux":
		_, err := deps.run.Run("systemctl", "--user", "is-active", svc.unit)
		return err == nil, nil
	case "windows":
		ownership, err := node.VerifyWindowsTaskOwnership(deps.run, svc.windowsConfigPath)
		if err != nil {
			return false, err
		}
		if !ownership.Exists {
			return false, nil
		}
		out, err := deps.run.Run("powershell", "-NoProfile", "-NonInteractive", "-Command",
			"(Get-ScheduledTask -TaskName '"+ownership.TaskName+"').State")
		if err != nil {
			return false, fmt.Errorf("doctor-task-state-query: %w", err)
		}
		switch state := strings.TrimSpace(string(out)); state {
		case "Ready", "Running":
			return true, nil
		case "Disabled":
			return false, nil
		default:
			return false, fmt.Errorf("doctor-task-state-query: unknown state %q", state)
		}
	default:
		return false, fmt.Errorf("unsupported platform %s", deps.goos)
	}
}
