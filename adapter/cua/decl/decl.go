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
var Declaration = proto.AdapterDecl{
	Name: "cua", Resource: "desktop:cua",
	Actions: []proto.ActionDecl{
		{Name: "list_apps", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false)},
		{Name: "list_windows", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"pid": intType, "app": strType, "on_screen_only": boolType,
		}, nil, false), AuditPlainFields: []string{"pid", "app", "on_screen_only"}},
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
			AuditPlainFields: []string{"element_token", "pid", "window_id", "delay_ms", "delivery_mode"},
		},
		{
			Name: "set_value", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"value": strType, "element_token": strType,
				"pid": intType, "window_id": intType,
				"delivery_mode": deliveryMode,
			}, []string{"value", "element_token"}, false),
			AuditPlainFields: []string{"element_token", "pid", "window_id", "delivery_mode"},
		},
		{
			Name: "press_key", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"key": strType, "modifiers": strList,
				"element_token": strType, "pid": intType, "window_id": intType,
				"delivery_mode": deliveryMode,
			}, []string{"key"}, false),
			AuditPlainFields: []string{"element_token", "pid", "window_id", "delivery_mode"},
		},
		{
			Name: "hotkey", Capability: "ui",
			InputSchema: proto.ObjectSchema(map[string]any{
				"keys":          strList,
				"element_token": strType, "pid": intType, "window_id": intType,
				"delivery_mode": deliveryMode,
			}, []string{"keys"}, false),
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
			AuditPlainFields: []string{"direction", "by", "amount", "element_token", "pid", "window_id", "delivery_mode"},
		},
	},
}
