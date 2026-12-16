package decl

import "github.com/zlxlabs/agent-remote-use/proto"

// AndroidPackagePattern 定义 Android 包名的段结构。
const AndroidPackagePattern = `^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`

// agentdeviceNoteAndroid 与 iOS 注记同结构，设备选择改成 serial。
const agentdeviceNoteAndroid = "session、serial 与 state 目录由节点按租约注入、传入被拒；只接受 schema 声明的参数，其余参数节点拒绝（BAD_REQUEST）；ref 只在本租约最新 snapshot 内有效，原样传入，不要编造或复用旧租约的 ref；不要自带 ~s 代数。"

func androidActions(phone bool) []proto.ActionDecl {
	openDesc := "在节点的安卓设备上打开指定 app（包名，如 com.android.settings）。ARU 差异：" + agentdeviceNoteAndroid + " 包名不进审计明文；命令 stderr 的提示不算失败；不开放 --activity/--launch-args/--test-ime。"
	if phone {
		openDesc += " 包名必须在该 target 的 allowed_apps 白名单内。"
	}
	fillSchema := proto.ObjectSchema(map[string]any{
		"ref":  map[string]any{"type": "string", "pattern": RefPattern},
		"text": strType,
	}, []string{"ref", "text"}, false)
	fillDesc := "向元素填写文本（替换现有值）。ARU 差异：" + agentdeviceNoteAndroid + " ref 来自本租约最新 snapshot；text 不进审计明文。"
	if phone {
		fillSchema = proto.ObjectSchema(map[string]any{
			"ref":      map[string]any{"type": "string", "pattern": RefPattern},
			"selector": strType,
			"text":     strType,
		}, []string{"text"}, false)
		fillDesc = "向元素填写文本（替换现有值）。ARU 差异：" + agentdeviceNoteAndroid + " 真机成功形状用 selector（如 id=\"android:id/input\" editable=true）；ref 形式会先复核身份。text 不进审计明文。"
	}
	return []proto.ActionDecl{
		{Name: "open", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"bundle_id": map[string]any{"type": "string", "pattern": AndroidPackagePattern},
		}, []string{"bundle_id"}, false),
			Description: openDesc},
		{Name: "snapshot", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			Description: "读取当前界面的可访问性元素树，返回 @e<N> ref 供后续动作引用。ARU 差异：" + agentdeviceNoteAndroid + " 无参数（节点固定带 -i）。"},
		{Name: "get", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ref": map[string]any{"type": "string", "pattern": RefPattern},
		}, []string{"ref"}, false), AuditPlainFields: []string{"ref"},
			Description: "读取元素的文本（固定 get text）。ARU 差异：" + agentdeviceNoteAndroid + " ref 来自本租约最新 snapshot；过期 ref 的成功+warning 形状按失败返回。"},
		{Name: "is", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"selector": strType,
		}, []string{"selector"}, false),
			Description: "检查 selector 匹配的元素是否可见（固定 predicate visible）。ARU 差异：" + agentdeviceNoteAndroid + " 只收 selector 表达式，不收裸 ref；selector 不进审计明文。"},
		{Name: "press", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ref": map[string]any{"type": "string", "pattern": RefPattern},
		}, []string{"ref"}, false), AuditPlainFields: []string{"ref"},
			Description: "点按元素。ARU 差异：" + agentdeviceNoteAndroid + " 固定带 --settle；ref 来自本租约最新 snapshot，下发前内部 snapshot 复核身份。"},
		{Name: "fill", Capability: "ui", InputSchema: fillSchema, AuditPlainFields: []string{"ref"},
			Description: fillDesc},
		{Name: "type", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"text": strType,
		}, []string{"text"}, false),
			Description: "向当前焦点元素键入文本（追加，不替换）。ARU 差异：" + agentdeviceNoteAndroid + " text 不进审计明文；不加 --test-ime。"},
		{Name: "scroll", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"direction": enum("down"),
			"amount":    map[string]any{"type": "number", "exclusiveMinimum": 0, "maximum": 1},
		}, []string{"direction", "amount"}, false), AuditPlainFields: []string{"direction", "amount"},
			Description: "按视口比例滚动（amount 是 0 到 1 之间的比例，录制值 0.4）。ARU 差异：" + agentdeviceNoteAndroid + " 方向目前只开放 down。"},
		{Name: "back", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			Description: "应用内返回。ARU 差异：" + agentdeviceNoteAndroid + " 无参数（节点固定带 --in-app）。"},
		{Name: "wait", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ms": map[string]any{"type": "integer", "minimum": 1, "maximum": 30000},
		}, []string{"ms"}, false), AuditPlainFields: []string{"ms"},
			Description: "等待指定毫秒（上限 30000）。ARU 差异：" + agentdeviceNoteAndroid},
		{Name: "screenshot", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			FileFields:  proto.FileFieldDecl{Output: []string{"path"}},
			Description: "截取屏幕。ARU 差异：" + agentdeviceNoteAndroid + " 落盘路径由节点按租约分配；结果里的 path 是 ARU 文件 ID。"},
	}
}

// DeclarationAndroidEmu 是 android-emu 资源声明。
var DeclarationAndroidEmu = proto.AdapterDecl{
	Name: "agentdevice", Resource: ResourceAndroidEmu,
	Actions: androidActions(false),
}

// DeclarationAndroidPhone 是 android-phone 资源声明（fill 额外开放 selector）。
var DeclarationAndroidPhone = proto.AdapterDecl{
	Name: "agentdevice", Resource: ResourceAndroidPhone,
	Actions: androidActions(true),
}
