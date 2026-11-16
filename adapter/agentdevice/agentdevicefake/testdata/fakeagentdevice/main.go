// 独立构建的假 agent-device CLI（go build 本目录得到二进制），供假 CLI 由
// 独立进程 spawn 的测试使用（cmd/aru e2e：真实 aru 节点进程调它）。回放
// 引擎与 helper 进程模式共用 agentdevicefake 包；场景与录制路径经
// ARU_TEST_AGENTDEVICE_* 环境变量传入。仅测试基础设施，生产代码不得 import。
package main

import (
	"os"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
)

func main() {
	os.Exit(agentdevicefake.Run())
}
