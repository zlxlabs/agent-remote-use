package agentdevice

import (
	"encoding/json"
	"strings"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// iosOpenTimeout 是 ios-device open 主成功录制（01）里的 --timeout 值。34/60/70
// 三条错误/变体录制用了 180000，与 01 不一致；节点按卡面成功回放清单钉住 01
// 的形状，不开放给调用方。
const iosOpenTimeout = "600000"

// iosDeviceActions 是 ios-device 动作白名单：在 ios-sim 基础表上去掉 type
// （锁定决策 4：真机录制 10/10b/10e 三次尝试均 TEXT_INPUT_NOT_FOCUSED 且触发
// runner 重启，契约红线 4，文本输入只走 fill），加上真机录制的 home（17）；
// 其余动作与 ios-sim 同参（fill 仅 ref 形状，成功录制 09）。
var iosDeviceActions = func() map[string]actionSpec {
	out := make(map[string]actionSpec, len(actions))
	for k, v := range actions {
		if k == "type" {
			continue
		}
		out[k] = v
	}
	out["home"] = actionSpec{}
	return out
}()

// invokeDeviceArgs 返回 target 在一次 tool 调用里的设备选择参数。ios-device
// 只有 open 带 --udid/--platform（录制 01），其余命令 daemon 按 session 路由、
// 不带设备参数（录制 03/05/07/17 等）；android/ios-sim 维持全命令带设备选择。
func (t Target) invokeDeviceArgs(tool string) []string {
	if t.Resource != decl.ResourceIOSDevice {
		return t.deviceArgs()
	}
	if tool == "open" {
		return []string{"--udid", t.Udid, "--platform", platformIOS}
	}
	return nil
}

// iosEnv 返回当前绑定资源需要追加的 producer env 变量：ios-device 注入签名
// 变量（锁定决策 3，录制 env.json 为证），其它资源不注入。多 target 的宿主
// Adapter 不直接发调用，资源未绑定时无可匹配 target、返回 nil。
func iosEnv(a *Adapter) []string {
	for i := range a.cfg.Targets {
		if a.cfg.Targets[i].Resource == a.resource {
			t := a.cfg.Targets[i]
			if t.Resource != decl.ResourceIOSDevice {
				return nil
			}
			vars := []string{"AGENT_DEVICE_IOS_TEAM_ID=" + t.IosTeamID}
			if t.IosBundleID != "" {
				vars = append(vars, "AGENT_DEVICE_IOS_BUNDLE_ID="+t.IosBundleID)
			}
			return vars
		}
	}
	return nil
}

// mapIOSDeviceFailure 识别 iOS 真机签名/信任类失败形状并映射 PERMISSION_MISSING
// （锁定决策 5：不新增错误码，消息带上游原 code）：
//   - 03a 证书未信任：details.reason 是通用 IOS_RUNNER_CONNECT_TIMEOUT（等价
//     于无专用 reason），唯一判据是 details.xcodebuild.stderr 含 "not trusted"；
//   - 71 / 现场实录：details.reason=signing_provisioning_profile_missing——
//     设备未登记、Team ID 配错、免费描述文件 7 天过期三者上游同形状；
//   - devtools_security_developer_mode_disabled：宿主 DevToolsSecurity 关闭
//     （现场实录形状未入库，按 reason 字面量识别）。
//
// 其余形状返回 nil 交回通用映射；不重试。
func mapIOSDeviceFailure(raw json.RawMessage) error {
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details *struct {
			Reason     string `json:"reason"`
			Xcodebuild *struct {
				Stderr string `json:"stderr"`
			} `json:"xcodebuild"`
		} `json:"details"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return nil
	}
	if e.Details == nil {
		return nil
	}
	switch {
	case e.Details.Xcodebuild != nil && strings.Contains(e.Details.Xcodebuild.Stderr, "not trusted"):
		return proto.NewError(proto.PERMISSION_MISSING,
			"agent-device "+e.Code+": "+e.Message+
				"；iPad 上未信任开发者证书：设置 → 通用 → VPN 与设备管理 → 信任该开发者证书后重试")
	case e.Details.Reason == "signing_provisioning_profile_missing":
		return proto.NewError(proto.PERMISSION_MISSING,
			"agent-device "+e.Code+": "+e.Message+
				"；签名描述文件缺失：团队下未登记该设备、Team ID 配错或免费描述文件已过期（7 天），需在 Xcode 续签/登记后重试")
	case e.Details.Reason == "devtools_security_developer_mode_disabled":
		return proto.NewError(proto.PERMISSION_MISSING,
			"agent-device "+e.Code+": "+e.Message+
				"；宿主 Mac 需 sudo DevToolsSecurity -enable 后重试")
	}
	return nil
}
