package decl

import "github.com/zlxlabs/agent-remote-use/proto"

// agentdevice 适配器声明（纯数据，网关和节点都用）：上游是 npm 包
// agent-device@0.21.37 的 CLI（mac-studio LaunchAgent 下真机录制，PR #122，
// 契约文档 docs/ref/agentdevice-contract-0.21.37.md）。节点逐调用 exec 固定
// 绝对路径的 CLI（argv 数组不经 shell），会话/设备/状态目录由节点按租约注入。
//
// 只放行 testdata/0.21.37 录制过的动作与参数子集；无 close 动作——会话生命
// 周期完全归节点（回收时对 aru-<租约ID> 发一次 plain close，再以 claim store
// 两个视图后置核验），消除「Agent 已 close、回收再 close 判 SESSION_NOT_FOUND
// 怎么办」的歧义。daemon stop / device release --stale / 脚本与录屏类命令
// 一律不声明。所有动作 Abortable=false（零值）：杀 CLI 子进程不取消 daemon 里
// 的动作，回收走隔离或后置核验，不当中止。

const (
	// RefPattern 是严格 ref 语法：快照 ref 只有 @e<N> 一种（testdata 全部录制）。
	// 带代数的 pinned ref 上游 0.21.37 未录制到，不开放。
	RefPattern = `^@e[0-9]+$`
	// BundleIDPattern 是 iOS bundle id 的反向域名形状（录制值
	// com.apple.MobileAddressBook）；调用方传入的 bundle id 必须匹配。
	BundleIDPattern = `^[A-Za-z][A-Za-z0-9-]*(?:\.[A-Za-z0-9-]+)+$`
)

var (
	strType = map[string]any{"type": "string"}
	intType = map[string]any{"type": "integer"}
)

func enum(values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values}
}

const (
	// ResourceIOSSim 是 iOS 模拟器资源名（原 agentdevice 资源，无冒号、无别名）。
	ResourceIOSSim = "ios-sim"
	// ResourceAndroidEmu 是专用安卓模拟器资源名。
	ResourceAndroidEmu = "android-emu"
	// ResourceAndroidPhone 是 USB 安卓真手机资源名；open 受 allowed_apps 约束。
	ResourceAndroidPhone = "android-phone"
	// ResourceIOSDevice 是 USB iPad/iPhone 真机资源名；open 受 allowed_apps 约束，
	// 签名变量（ios_team_id/ios_bundle_id）由节点注入 producer env。
	ResourceIOSDevice = "ios-device"
)

// agentdeviceNote 是各动作共有的 ARU 差异：会话、设备与状态目录由节点注入。
const agentdeviceNote = "session、udid 与 state 目录由节点按租约注入、传入被拒；只接受 schema 声明的参数，其余参数节点拒绝（BAD_REQUEST）；ref 只在本租约最新 snapshot 内有效，原样传入，不要编造或复用旧租约的 ref；不要自带 ~s 代数。"

var Declaration = proto.AdapterDecl{
	Name: "agentdevice", Resource: ResourceIOSSim,
	Actions: []proto.ActionDecl{
		{Name: "open", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"bundle_id": map[string]any{"type": "string", "pattern": BundleIDPattern},
		}, []string{"bundle_id"}, false),
			Description: "在节点的 iOS 模拟器上打开指定 app（bundle id，如 com.apple.MobileAddressBook）。ARU 差异：" + agentdeviceNote + " bundle id 不进审计明文；命令 stderr 的提示不算失败。"},
		{Name: "snapshot", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			Description: "读取模拟器当前界面的可访问性元素树，返回 @e<N> ref 供后续动作引用。ARU 差异：" + agentdeviceNote + " 无参数（节点固定带 -i）。"},
		{Name: "get", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ref": map[string]any{"type": "string", "pattern": RefPattern},
		}, []string{"ref"}, false), AuditPlainFields: []string{"ref"},
			Description: "读取元素的文本（固定 get text）。ARU 差异：" + agentdeviceNote + " ref 来自本租约最新 snapshot。"},
		{Name: "is", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"selector": strType,
		}, []string{"selector"}, false),
			Description: "检查 selector 匹配的元素是否可见（固定 predicate visible）。ARU 差异：" + agentdeviceNote + " 只收 selector 表达式（如 label=\"添加\"），不收裸 ref（上游 INVALID_ARGS）；selector 不进审计明文。"},
		{Name: "press", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ref": map[string]any{"type": "string", "pattern": RefPattern},
		}, []string{"ref"}, false), AuditPlainFields: []string{"ref"},
			Description: "点按元素。ARU 差异：" + agentdeviceNote + " 固定带 --settle（录制过的唯一形状），上游等到界面稳定并在结果里返回 diff；ref 来自本租约最新 snapshot。"},
		{Name: "fill", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ref":  map[string]any{"type": "string", "pattern": RefPattern},
			"text": strType,
		}, []string{"ref", "text"}, false), AuditPlainFields: []string{"ref"},
			Description: "向元素填写文本（替换现有值）。ARU 差异：" + agentdeviceNote + " ref 来自本租约最新 snapshot；text 不进审计明文。"},
		{Name: "type", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"text": strType,
		}, []string{"text"}, false),
			Description: "向当前焦点元素键入文本（追加，不替换）。ARU 差异：" + agentdeviceNote + " text 不进审计明文。"},
		{Name: "scroll", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"direction": enum("down"),
			"amount":    map[string]any{"type": "number", "exclusiveMinimum": 0, "maximum": 1},
		}, []string{"direction", "amount"}, false), AuditPlainFields: []string{"direction", "amount"},
			Description: "按视口比例滚动（amount 是 0 到 1 之间的比例，录制值 0.4 约 220px）。ARU 差异：" + agentdeviceNote + " 方向目前只开放 down（唯一录制的方向）；自动避让键盘。"},
		{Name: "back", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			Description: "应用内返回（iOS 为左缘滑动，屏幕没变化时上游报失败）。ARU 差异：" + agentdeviceNote + " 无参数（节点固定带 --in-app）。"},
		{Name: "wait", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ms": map[string]any{"type": "integer", "minimum": 1, "maximum": 30000},
		}, []string{"ms"}, false), AuditPlainFields: []string{"ms"},
			Description: "等待指定毫秒（上限 30000，保证在调用超时内完成）。ARU 差异：" + agentdeviceNote},
		{Name: "screenshot", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			FileFields:  proto.FileFieldDecl{Output: []string{"path"}},
			Description: "截取模拟器屏幕（默认后端不依赖 XCTest runner，界面卡死时仍可用）。ARU 差异：" + agentdeviceNote + " 落盘路径由节点按租约分配；结果里的 path 是 ARU 文件 ID，用 aru file get 取回。"},
	},
}

// DeclarationIOSDevice 是 ios-device（USB iPad/iPhone 真机）资源声明。
// 动作表不含 type：真机录制 10/10b/10e 三次尝试均 TEXT_INPUT_NOT_FOCUSED
// 且触发 runner 重启（契约红线 4），文本输入只走 fill。
var DeclarationIOSDevice = proto.AdapterDecl{
	Name: "agentdevice", Resource: ResourceIOSDevice,
	Actions: []proto.ActionDecl{
		{Name: "open", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"bundle_id": map[string]any{"type": "string", "pattern": BundleIDPattern},
		}, []string{"bundle_id"}, false),
			Description: "在 USB 连接的 iPad/iPhone 上打开指定 app（bundle id，如 com.apple.Preferences）。ARU 差异：" + agentdeviceNote + " 包名必须在该 target 的 allowed_apps 白名单内；bundle id 不进审计明文；命令 stderr 的提示不算失败。"},
		{Name: "snapshot", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			Description: "读取真机当前界面的可访问性元素树，返回 @e<N> ref 供后续动作引用。ARU 差异：" + agentdeviceNote + " 无参数（节点固定带 -i）；iPad 分栏布局下侧栏与右栏都在树里；软键盘展开时节点数约为首页 3 倍以上。"},
		{Name: "get", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ref": map[string]any{"type": "string", "pattern": RefPattern},
		}, []string{"ref"}, false), AuditPlainFields: []string{"ref"},
			Description: "读取元素的文本（固定 get text）。ARU 差异：" + agentdeviceNote + " ref 来自本租约最新 snapshot；过期 ref 的成功+warning 形状按失败返回。"},
		{Name: "is", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"selector": strType,
		}, []string{"selector"}, false),
			Description: "检查 selector 匹配的元素是否可见（固定 predicate visible）。ARU 差异：" + agentdeviceNote + " 只收 selector 表达式，不收裸 ref；优先用 id=\"<identifier>\"（label= 可能命中多个被拒）；selector 命令之后请重新 snapshot 再用 ref。"},
		{Name: "press", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ref": map[string]any{"type": "string", "pattern": RefPattern},
		}, []string{"ref"}, false), AuditPlainFields: []string{"ref"},
			Description: "点按元素。ARU 差异：" + agentdeviceNote + " 固定带 --settle，上游等到界面稳定并返回 diff；ref 来自本租约最新 snapshot；系统设置内的「关机」「传输或还原 iPad」等危险项不会被节点拦截，点按由调用方自负。"},
		{Name: "fill", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ref":  map[string]any{"type": "string", "pattern": RefPattern},
			"text": strType,
		}, []string{"ref", "text"}, false), AuditPlainFields: []string{"ref"},
			Description: "向元素填写文本（替换现有值）。ARU 差异：" + agentdeviceNote + " ref 来自本租约最新 snapshot；中文文本在中文输入法下可能回读不一致而失败，优先英文/ASCII；text 不进审计明文。"},
		{Name: "scroll", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"direction": enum("down"),
			"amount":    map[string]any{"type": "number", "exclusiveMinimum": 0, "maximum": 1},
		}, []string{"direction", "amount"}, false), AuditPlainFields: []string{"direction", "amount"},
			Description: "按视口比例滚动（amount 是 0 到 1 之间的比例，录制值 0.4）。ARU 差异：" + agentdeviceNote + " 方向目前只开放 down（唯一录制的方向）。"},
		{Name: "back", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			Description: "应用内返回（iOS 为左缘滑动，屏幕没变化时上游报失败）。ARU 差异：" + agentdeviceNote + " 无参数（节点固定带 --in-app）；iPad 分栏布局常无可返回层级，改用 ref 点可见的返回/关闭控件。"},
		{Name: "home", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			Description: "回到主屏幕。ARU 差异：" + agentdeviceNote + " 无参数。"},
		{Name: "wait", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{
			"ms": map[string]any{"type": "integer", "minimum": 1, "maximum": 30000},
		}, []string{"ms"}, false), AuditPlainFields: []string{"ms"},
			Description: "等待指定毫秒（上限 30000，保证在调用超时内完成）。ARU 差异：" + agentdeviceNote},
		{Name: "screenshot", Capability: "ui", InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
			FileFields:  proto.FileFieldDecl{Output: []string{"path"}},
			Description: "截取真机屏幕（走 Xcode 截图管线，首次调用会先构建/安装 runner）。ARU 差异：" + agentdeviceNote + " 落盘路径由节点按租约分配；结果里的 path 是 ARU 文件 ID，用 aru file get 取回。"},
	},
}

// Declarations 是本适配器当前对外声明的资源闭集。网关 init 遍历本切片注册。
var Declarations = []proto.AdapterDecl{Declaration, DeclarationAndroidEmu, DeclarationAndroidPhone, DeclarationIOSDevice}

// ForResource 返回指定资源名的声明。未知名仍返回 ios 声明改 resource，
// 避免节点 Decl() 在配置已校验后落到空 Actions。
func ForResource(resource string) proto.AdapterDecl {
	for _, d := range Declarations {
		if d.Resource == resource {
			return d
		}
	}
	d := Declaration
	d.Resource = resource
	return d
}

// KnownResource 报告 name 是否已在 Declarations 里。LoadConfig 用它拒绝
// 未声明的 target.resource。
func KnownResource(name string) bool {
	for _, d := range Declarations {
		if d.Resource == name {
			return true
		}
	}
	return false
}
