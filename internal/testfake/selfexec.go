// Package testfake 是测试二进制自执行假上游的分流入口：TestMain 第一件事
// 调 ExecHelper，命中环境变量则跑假上游并退出，绝不构建 aru。
//
// 消费者：cmd/aru、node、adapter/desktop、adapter/agentdevice 各包 TestMain，
// 以及把包装脚本当 Command/Bin 的 e2e 夹具。生产代码不得 import。
package testfake

import (
	"os"
	"strconv"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	fakedesktop "github.com/zlxlabs/agent-remote-use/internal/testfake/desktop"
	fakewebbridge "github.com/zlxlabs/agent-remote-use/internal/testfake/webbridge"
)

const (
	// EnvName 是 TestMain 分流用的环境变量。值见 Kind*。
	EnvName = "ARU_TEST_FAKE"
	// KindWebBridge 让测试二进制充当假 WebBridge 守护进程。
	KindWebBridge = "webbridge"
	// KindDesktop 让测试二进制充当假 agent-desktop CLI。
	KindDesktop = "desktop"
)

// ExecHelper 若当前进程是假上游 helper 则运行对应 Main 并 os.Exit；否则返回。
func ExecHelper() {
	switch os.Getenv(EnvName) {
	case KindWebBridge:
		fakewebbridge.Main()
		os.Exit(0)
	case KindDesktop:
		fakedesktop.Main()
		os.Exit(0)
	}
	if os.Getenv(agentdevicefake.EnvMarker) != "" {
		os.Exit(agentdevicefake.Run())
	}
}

// WriteCommand 写一个包装脚本：设置分流环境变量后 exec 当前测试二进制。
// dest 是给被测系统 spawn 的路径；kind 是 KindWebBridge 或 KindDesktop。
func WriteCommand(dest, kind string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	script := "#!/bin/sh\nexport " + EnvName + "=" + kind + "\n"
	if kind == KindDesktop {
		script += "export ARU_ARGV_FILE=\"$(dirname \"$0\")/argv.bin\"\n"
		script += "export GORACE=\"${GORACE:+$GORACE }atexit_sleep_ms=0\"\n"
	}
	script += "exec " + strconv.Quote(self) + " -test.run='^$' -- \"$@\"\n"
	return os.WriteFile(dest, []byte(script), 0o755)
}
