package decl

import "github.com/zlxlabs/agent-remote-use/proto"

// runScriptDescription 面向 Agent：动作用途加 ARU 与上游的差异，经
// device_tools 下发。提成常量供 decl_test 的 DeepEqual 字面比较引用。
const runScriptDescription = "在本租约的 ego Space 内执行 JS 脚本操作浏览器，需令牌与节点都允许 exec。ARU 差异：脚本用节点注入的 aru.space 建空间，不要用固定空间名（多槽时会把多个 Agent 带进同一空间）；files 数组用 aru-file:<文件ID>，脚本里 aru.files 是设备本机路径；output 传 null 由节点分配输出路径，脚本把产物写入 aru.output，结果的 output 是 ARU 文件 ID；stdout 和 stderr 是文本预览，非 UTF-8 时预览为空；超限时 stdout_overflow 和 stderr_overflow 分别是超出内联上限的尾部文件 ID，超限或非 UTF-8 时 stdout_file 和 stderr_file 分别是完整原始字节文件 ID；需要完整内容时用 stdout_file 或 stderr_file，不要拼接预览和尾部（预览可能在字符边界截短）；等待用 page.waitForTimeout，Windows 版 ego 实测 await new Promise(setTimeout) 不返回直至超时；未配多槽时超时或取消会终止整个 ego 实例，Space 与页面状态不保留。"

var Declaration = proto.AdapterDecl{
	Name: "ego", Resource: "browser:ego:*",
	Actions: []proto.ActionDecl{{
		// runScriptDescription 与 echo/exec 一样面向 Agent，经 device_tools 下发；
		// 提成常量是为了 decl_test 的 DeepEqual 字面比较引用同一字符串。
		Description: runScriptDescription,
		Name:        "run_script", Capability: "exec", Abortable: true, AuditPlainFields: []string{"timeout_seconds"},
		InputSchema: proto.ObjectSchema(map[string]any{
			"script":          map[string]any{"type": "string", "minLength": 1},
			"files":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"output":          map[string]any{"type": "null", "description": "传 null 时节点分配输出路径，脚本写到 aru.output"},
			"timeout_seconds": map[string]any{"type": "integer"},
		}, []string{"script"}, false),
		FileFields: proto.FileFieldDecl{Input: []string{"files"}, Output: []string{"output", "stdout_overflow", "stderr_overflow", "stdout_file", "stderr_file"}},
	}},
}
