package main

import (
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
)

// R2-F5 回归：doctor 显式 custom.json 必须用该实际路径做派生查询/归属，
// 不换固定 node.json。改坏 runNodeChecks 重建固定路径会查询错误任务名而红。
func TestDoctorCustomConfigUsesCustomTaskIdentity(t *testing.T) {
	customPath := `C:\custom\custom.json`
	customTask, err := node.WindowsNodeTaskName(customPath)
	if err != nil {
		t.Fatal(err)
	}
	defaultTask, err := node.WindowsNodeTaskName(`C:\custom\node.json`)
	if err != nil {
		t.Fatal(err)
	}
	if customTask == defaultTask {
		t.Fatalf("custom and default identities must differ: %s", customTask)
	}
	definition, err := node.WindowsTaskXML(node.ServiceSpec{
		ArUPath: `C:\Program Files\aru\aru.exe`, ConfigPath: customPath,
		DataDir: `C:\custom`, User: `ARUNET\alice`,
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeDoctorSeqRunner{outs: [][]byte{definition, []byte("Ready\n")}}
	check := doctorServiceCheck(doctorDeps{goos: "windows", run: runner}, "node-service",
		doctorServiceNames{windowsConfigPath: customPath}, "aru join", "not loaded")
	if check.Status != "ok" {
		t.Fatalf("check=%+v, want ok for owned custom task", check)
	}
	if len(runner.calls) < 1 || !strings.Contains(strings.Join(runner.calls[0], " "), customTask) {
		t.Fatalf("service check queried %v, want custom task %s (not default %s)", runner.calls, customTask, defaultTask)
	}
	if strings.Contains(strings.Join(runner.calls[0], " "), defaultTask) && customTask != defaultTask {
		t.Fatalf("service check fell back to fixed node.json identity %s", defaultTask)
	}
}
