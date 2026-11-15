package decl

import "github.com/zlxlabs/agent-remote-use/proto"

// cua 适配器声明（纯数据，网关和节点都用）：上游是 trycua/cua 的 cua-driver
//（固定 0.41.2），经 `call <tool> <JSON>` 短进程调用预启动的本机守护进程。
// 首批只放行窗口目标（pid+window_id 或 element_token）的 9 个 ui 动作；
// desktop 目标、坐标点击、剪贴板、launch_app、bring_to_front、拖拽等一律
// 不声明（网关按声明默认拒绝）。`session` 与 `screenshot_out_file` 由节点
// 注入，不在调用方 schema 里。
//
// 参数白名单的来源与类型校验在 adapter/cua（执行代码，只给节点用）；
// 上游形状固定在 cua-driver-rs-v0.41.2（上游提交 86b5ea2d403017d224bb7a1057f1841668b0a68c）。

var (
	strType  = map[string]any{"type": "string"}
	intType  = map[string]any{"type": "integer"}
	boolType = map[string]any{"type": "boolean"}
	strList  = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
)

func enum(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}

var (
	deliveryMode = enum("background", "foreground")
	treeFormat   = enum("markdown", "elements", "both")
	imageFormat  = enum("png", "jpeg")
	scrollBy     = enum("line", "page")
)

// Declaration 声明 Name "cua" 承载 desktop:cua：与 agent-desktop 的 desktop
// 并存，租约层按桌面类互斥。节点数据目录存在 cua.json 时挂载本资源。
// 所有动作 Abortable=false（零值）：杀掉 call 子进程不等于取消守护进程里的动作。
// cuaSessionNote 是各动作共有的 ARU 差异：会话与截图输出路径由节点注入，
// 参数走白名单校验（decl 即白名单），平台间略有差异。
const cuaSessionNote = "session 与 screenshot_out_file 由节点按租约注入、传入被拒；只接受 schema 声明的参数，未知参数上游返回 BAD_REQUEST；参数按平台略有差异。"

var Declaration = proto.AdapterDecl{
	Name: "cua", Resource: "desktop:cua",
	Actions: []proto.ActionDecl{
		{Name: "list_apps", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			Description: "列出可定位的应用（返回 pid）。ARU 差异：" + cuaSessionNote},
		{Name: "list_windows", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"pid": intType, "app": strType, "on_screen_only": boolType,
		}, nil, false), AuditPlainFields: []string{"pid", "app", "on_screen_only"},
			Description: "列出应用的窗口，返回的 pid 与 window_id 用作后续动作的定位目标。ARU 差异：" + cuaSessionNote},
		{
			Name: "get_window_state", Capability: "ui",
			// required 含 window_id：Linux/Mac 的 live schema 都只必需 pid
			// （缺省由守护进程选窗），设计卡与 Mac/Windows 契约都要求显式
			// 窗口定位，故保持更严；录制见
			// testdata/macos-0.41.2/describe_get_window_state.out。
			InputSchema: proto.ObjectSchema(map[string]any{
				"pid": intType, "window_id": intType,
				"query":                      strType,
				"include_accessibility_tree": boolType,
				"include_screenshot":         boolType,
				"max_elements":               intType,
				"max_depth":                  intType,
				"max_dimension":              intType,
				"max_image_dimension":        intType,
				"tree_format":                treeFormat,
				"since":                      strType,
				"verbose":                    boolType,
				"full_output":                boolType,
				"display_only":               boolType,
				"screenshot_format":          imageFormat,
				"screenshot_quality":         intType,
			}, []string{"pid", "window_id"}, false),
			Description: "读取窗口状态与元素树，元素 token 供后续动作定位。ARU 差异：" + cuaSessionNote + " 必须带 pid+window_id（先用 list_windows 取得）；默认返回 markdown 树，传 tree_format:\"elements\" 才有逐元素 element_token；截图由节点落盘，结果的 screenshot_file_path 是 ARU 文件 ID，用 aru file get 取回。",
			// 截图路径由节点生成并经 JSON 参数 screenshot_out_file 交给守护进程写；
			// 结果里的本地路径经 finish 换成文件 ID。query 是界面查询词，不进白名单。
			FileFields: proto.FileFieldDecl{Output: []string{"screenshot_file_path"}},
			AuditPlainFields: []string{
				"pid", "window_id", "include_accessibility_tree", "include_screenshot",
				"max_elements", "max_depth", "max_dimension", "max_image_dimension",
				"tree_format", "since", "verbose", "full_output", "display_only",
				"screenshot_format", "screenshot_quality",
			},
		},
		{
			Name: "click", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"element_token": strType, "pid": intType, "window_id": intType,
				"button": enum("left", "right", "middle"), "count": intType,
				"modifier":      strList,
				"delivery_mode": deliveryMode,
			}, nil, false),
			Description:      "点击窗口或元素。ARU 差异：" + cuaSessionNote + " 结果 effect 为 unverifiable 时上游没能验证动作是否生效，必须再读窗口确认后才继续，不能当成功；本动作不可中止（回收只杀调用子进程，守护进程里的动作继续）。",
			AuditPlainFields: []string{"element_token", "pid", "window_id", "button", "count", "delivery_mode"},
		},
		{
			Name: "type_text", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"text":          strType,
				"element_token": strType, "pid": intType, "window_id": intType,
				"delay_ms":      intType,
				"delivery_mode": deliveryMode,
			}, []string{"text"}, false),
			Description:      "向窗口或元素键入文本，插在当前光标处，不是追加到末尾。ARU 差异：" + cuaSessionNote + " Windows 真机实测后台键入常返回 effect:unverifiable，必须读回字段确认后再继续，否则可能重复输入；重复调用前先用新调用 ID。",
			AuditPlainFields: []string{"element_token", "pid", "window_id", "delay_ms", "delivery_mode"},
		},
		{
			Name: "set_value", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"value": strType, "element_token": strType,
				"pid": intType, "window_id": intType,
				"delivery_mode": deliveryMode,
			}, []string{"value", "element_token"}, false),
			Description:      "直接设置元素值。ARU 差异：" + cuaSessionNote + " Mac 不接受 delivery_mode；设置后回读确认生效。",
			AuditPlainFields: []string{"element_token", "pid", "window_id", "delivery_mode"},
		},
		{
			Name: "press_key", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"key": strType, "modifiers": strList,
				"element_token": strType, "pid": intType, "window_id": intType,
				"delivery_mode": deliveryMode,
			}, []string{"key"}, false),
			Description:      "向窗口发送单个按键。ARU 差异：" + cuaSessionNote + " 结果 effect 为 unverifiable 时必须回读确认后才继续。",
			AuditPlainFields: []string{"element_token", "pid", "window_id", "delivery_mode"},
		},
		{
			Name: "hotkey", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"keys":          strList,
				"element_token": strType, "pid": intType, "window_id": intType,
				"delivery_mode": deliveryMode,
			}, []string{"keys"}, false),
			Description:      "向窗口发送组合键。ARU 差异：" + cuaSessionNote + " 后台对非焦点窗口发组合键会被拒（effect:refused）；不要自动把窗口切到前台，那会打断设备当前使用者，需要前台时先与任务发起方确认。",
			AuditPlainFields: []string{"element_token", "pid", "window_id", "delivery_mode"},
		},
		{
			Name: "scroll", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"direction": enum("up", "down", "left", "right"),
				"by":        scrollBy, "amount": intType,
				"element_token": strType, "pid": intType, "window_id": intType,
				"delivery_mode": deliveryMode,
			}, []string{"direction"}, false),
			Description:      "滚动窗口内容。ARU 差异：" + cuaSessionNote + " 结果 effect 为 unverifiable 时必须回读确认后才继续。",
			AuditPlainFields: []string{"direction", "by", "amount", "element_token", "pid", "window_id", "delivery_mode"},
		},
	},
}
