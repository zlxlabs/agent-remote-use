package decl

import "github.com/zlxlabs/agent-remote-use/proto"

// exec 适配器声明：资源是独立的 exec 资源，不依赖桌面会话（#313：可单租、
// 锁屏可用）。能力分级里 exec 默认关：网关校验令牌 capabilities，节点校验设备配置。
var Declaration = proto.AdapterDecl{
	Name: "exec", Resource: "exec",
	Actions: []proto.ActionDecl{{
		// Description 面向 Agent：动作用途加 ARU 与上游的差异，经 device_tools 下发。
		Description: "在设备上以 argv 直接执行程序（不经 shell）。ARU 差异：需令牌与节点都允许 exec；argv 数组元素可用 aru-file:<文件ID> 引用上传文件，节点换成设备本机路径；cwd 是可选的已存在绝对路径工作目录，留空用租约目录；env 叠加到设备进程环境（同名键覆盖），显式 PATH 查找裸命令时只搜索绝对目录，找不到报 BAD_REQUEST；值可用 aru-secret:<名称> 占位符由 secrets 提供真值，审计只存 HMAC；stdin 接受 aru-file:<文件ID>，文件字节作为子进程标准输入；stdout/stderr 超出内联上限的部分写入溢出文件，结果的 stdout_overflow/stderr_overflow 是 ARU 文件 ID，用 aru file get 取回；超时进程被终止且结果 timeout 为 true，stdio_truncated 为 true 表示输出不完整。",
		Name:        "exec",
		Capability:  "exec",
		InputSchema: proto.ObjectSchema(map[string]any{
			"argv":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"timeout_seconds": map[string]any{"type": "integer"},
			"secrets":         map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
			"cwd":             map[string]any{"type": "string"},
			"env":             map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
			"stdin":           map[string]any{"type": "string"},
		}, []string{"argv"}, false),
		// argv / stdin 是输入：aru-file: 占位符由节点换成绝对路径，其他值
		// 原样传递。stdin 由 prepare 通用文件字段通道替换，argv 由 exec 适配器
		// 自己替换（顺序：适配器先、通用通道后，互不重叠）。
		// 溢出字段是输出：stdout/stderr 超 StreamCap 的尾部由节点写到租约目录
		// 并在结果里给出路径；完整原始字节另落入 stdout_file/stderr_file。
		// finish 阶段回传网关换成文件 ID。保留 overflow 字段名向后兼容。
		FileFields: proto.FileFieldDecl{
			Input:      []string{"stdin"},
			MixedInput: []string{"argv"},
			Output:     []string{"stdout_overflow", "stderr_overflow", "stdout_file", "stderr_file"},
		},
		// argv / timeout_seconds 是排障定位字段；secrets 由网关按 map 逐值 HMAC；
		// env 不在白名单：网关整字段 HMAC，真值不落明文（#313）。
		AuditPlainFields: []string{"argv", "timeout_seconds"},
	}},
}

// StreamCap 是 stdout/stderr 内联保留的上限；超出部分写溢出文件回传。
const StreamCap = 1 << 20

// SecretRefPrefix 是 argv 中的秘密占位符前缀：aru-secret:<name>，真值在
// Secrets[name]。调用方用 --secret-arg 提供真值；审计只存真值的 HMAC。
const SecretRefPrefix = "aru-secret:"

// Params 是 exec 动作调用方可见的参数结构（wire 契约，网关审计与节点
// 执行共用）。节点注入的执行上下文（租约目录/租约/调用标识）不在这里——
// 调用方 JSON 无法注入内部字段（correctness-exec-lease-dir-overwrite）。
type Params struct {
	Argv           []string `json:"argv"`
	TimeoutSeconds int64    `json:"timeout_seconds,omitempty"`
	// Secrets 提供 argv 与 env 值中 aru-secret:<name> 占位符的真值。落库时
	// 值被网关打码成 HMAC；WS 下发与节点执行用真值。
	Secrets map[string]string `json:"secrets,omitempty"`
	// Cwd 是可选工作目录：非空必须是已存在的绝对路径目录，否则 BAD_REQUEST；
	// 留空用租约目录（#313）。
	Cwd string `json:"cwd,omitempty"`
	// Env 叠加到设备当前进程环境（同名键覆盖）；键须非空且不含 = 与 NUL，
	// 显式 PATH 用于查找裸命令，仅搜索绝对目录；未找到时报 BAD_REQUEST。
	// 值可含 aru-secret:<name> 占位符。不在审计白名单：网关整字段 HMAC。
	Env map[string]string `json:"env,omitempty"`
	// Stdin 是可选的 aru-file:<id>：prepare 通用通道拉取后换成本机绝对路径，
	// 适配器把文件字节作为子进程标准输入。
	Stdin string `json:"stdin,omitempty"`
}

// Internal 是节点 authorize 后发给适配器的执行信封：调用方参数加节点注入
// 的执行上下文。租约目录始终由节点用租约目录填充（进程工作目录与溢出文件
// 位置），租约与调用标识用于进程归属与 cancel 定位；缺租约目录时拒绝执行。
type Internal struct {
	Params     Params `json:"params"`
	LeaseDir   string `json:"lease_dir"`
	LeaseID    string `json:"lease_id"`
	DispatchID string `json:"dispatch_id"`
}

// Result 是 exec 动作的结果结构。合法 UTF-8 且未超 StreamCap 时 stdout/stderr
// 内联；超限时内联截断到完整 rune 边界，完整原始字节落入 *File 字段。
// 含非法 UTF-8 时内联置空、Encoding 为 binary，完整字节仍走 *File。
// Overflow 仍是超 StreamCap 的尾部（向后兼容）；finish 阶段回传换文件 ID。
type Result struct {
	ExitCode int    `json:"exit_code"`
	Signal   string `json:"signal,omitempty"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	// 总字节数：验证者可核对溢出文件与内联部分是否拼出完整输出。
	StdoutBytes int64 `json:"stdout_bytes,omitempty"`
	StderrBytes int64 `json:"stderr_bytes,omitempty"`
	// 溢出文件绝对路径；未溢出时为空。内容是超 StreamCap 的尾部。
	StdoutOverflow string `json:"stdout_overflow,omitempty"`
	StderrOverflow string `json:"stderr_overflow,omitempty"`
	// 完整原始字节文件；超 StreamCap 或非 UTF-8 时非空。
	StdoutFile string `json:"stdout_file,omitempty"`
	StderrFile string `json:"stderr_file,omitempty"`
	// utf-8 或 binary。非 UTF-8 时对应内联字段为空，绝不含 U+FFFD。
	StdoutEncoding string `json:"stdout_encoding,omitempty"`
	StderrEncoding string `json:"stderr_encoding,omitempty"`
	// Timeout=true 表示进程因超时被终止；Canceled=true 表示因 call cancel
	// 被终止；两者都为 false 时进程自行退出。
	Timeout  bool `json:"timeout,omitempty"`
	Canceled bool `json:"canceled,omitempty"`
	// StdioTruncated=true 表示强收时 stdout/stderr 未读到 EOF，输出不完整。
	StdioTruncated bool `json:"stdio_truncated,omitempty"`
}
