package agentdevice

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// androidOpenTimeout 是安卓 open 录制里每条成功形状都带的 --timeout 值
// （emu/phone 01、01b）。节点固定注入，不开放给调用方。
const androidOpenTimeout = "180000"

// getExpiredWarning 是安卓（及 iOS 钉住过期）get 对过期 ref 的 data.warning
// 原文字面量（emu/phone 15、pinned 09）。适配器见此形状返回失败，不把
// 可能过期的文本当成功交给 Agent。
const getExpiredWarning = "The UI may have changed since these refs were issued, so they no longer represent current device state. Take a new snapshot before relying on or interacting with them."

var androidPackageRe = regexp.MustCompile(decl.AndroidPackagePattern)

// agentdevice-ref-expired: 0.21.37 pinned get warning, with variable ref and generations.
var pinnedGetExpiredWarning = regexp.MustCompile(`^Ref @e[0-9]+ was minted from snapshot s[0-9]+ but the session's ref frame is now s[0-9]+ — re-run snapshot -i\.$`)

// fillNonEditableWarning 是真机 fill 落到非输入框时 data.warning 的判别
// 片段（phone 09b：resolved to "android.widget.TextView", attempting fill anyway.）。
const fillNonEditableWarning = `resolved to "android.widget.TextView", attempting fill anyway.`

func validateAndroidTarget(t Target, keys map[string]json.RawMessage) error {
	if _, ok := keys["udid"]; ok {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" android target must not have udid")
	}
	// iOS 签名变量只属于 ios-device；android target 带上一律 BAD_REQUEST。
	if _, ok := keys["ios_team_id"]; ok {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" android target must not have ios_team_id")
	}
	if _, ok := keys["ios_bundle_id"]; ok {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" android target must not have ios_bundle_id")
	}
	if t.Serial == "" {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" android target serial is required")
	}
	if t.Resource == decl.ResourceAndroidPhone {
		if _, ok := keys["allowed_apps"]; !ok || len(t.AllowedApps) == 0 {
			return proto.NewError(proto.BAD_REQUEST, ConfigFile+" android-phone target allowed_apps is required and must not be empty")
		}
	}
	// 条目形状校验对所有 android target 生效（android-emu 带 allowed_apps 时
	// 同样按反向 DNS/唯一 "*" 校验，既有期望不变）。
	return validateAllowedApps(t)
}

// validateAllowedApps 校验 allowed_apps 语义（android-phone 与 ios-device
// 同语义，锁定决策 2）：每项反向 DNS bundle id，或唯一元素 "*" 全放开。
func validateAllowedApps(t Target) error {
	if len(t.AllowedApps) == 1 && t.AllowedApps[0] == "*" {
		return nil
	}
	for _, app := range t.AllowedApps {
		if app == "*" {
			return proto.NewError(proto.BAD_REQUEST, ConfigFile+` allowed_apps "*" must be the only entry`)
		}
		pattern := bundleIDRe
		if t.Platform == platformAndroid {
			pattern = androidPackageRe
		}
		if !pattern.MatchString(app) {
			return proto.NewError(proto.BAD_REQUEST, ConfigFile+" allowed_apps entry must be a reverse-DNS package name like com.android.settings")
		}
	}
	return nil
}

func (a *Adapter) actionTable() map[string]actionSpec {
	if a.resource == decl.ResourceIOSDevice {
		return iosDeviceActions
	}
	if a.resource == decl.ResourceAndroidPhone {
		return androidPhoneActions
	}
	if a.resource == decl.ResourceAndroidEmu {
		return androidEmuActions
	}
	return actions
}

func checkAndroidPackage(v string) error {
	if !androidPackageRe.MatchString(v) {
		return proto.NewError(proto.BAD_REQUEST, "parameter bundle_id must be an Android package name like com.android.settings")
	}
	return nil
}

var androidEmuActions = func() map[string]actionSpec {
	out := make(map[string]actionSpec, len(actions))
	for k, v := range actions {
		out[k] = v
	}
	out["open"] = actionSpec{params: map[string]paramSpec{"bundle_id": strSpec(checkAndroidPackage)}, required: []string{"bundle_id"}}
	return out
}()

// androidPhoneActions 在 iOS/emu 白名单上把 fill 改成 ref 与 selector 二选一
// （真机成功录制 09 是 selector；09b 的 ref 形状用于 warning→失败）。
var androidPhoneActions = func() map[string]actionSpec {
	out := make(map[string]actionSpec, len(androidEmuActions)+1)
	for k, v := range androidEmuActions {
		out[k] = v
	}
	out["fill"] = actionSpec{
		params: map[string]paramSpec{
			"ref":      strSpec(checkRef),
			"selector": strSpec(checkSelector),
			"text":     strSpec(nil),
		},
		required: []string{"text"},
	}
	return out
}()

func (t Target) deviceArgs() []string {
	// ios-device 的 close 等非 open 命令不带设备参数（录制 35）；设备选择只在
	// open（invokeDeviceArgs）与 device status（statusDeviceArgs）。
	if t.Resource == decl.ResourceIOSDevice {
		return nil
	}
	if t.Platform == platformAndroid {
		return []string{"--serial", t.Serial, "--platform", "android"}
	}
	return []string{"--udid", t.Udid}
}

func (t Target) statusDeviceArgs() []string {
	// ios-device 的 device status 带 --udid/--platform（录制 32/37）。
	if t.Resource == decl.ResourceIOSDevice {
		return []string{"--udid", t.Udid, "--platform", platformIOS}
	}
	if t.Platform == platformAndroid {
		return []string{"--serial", t.Serial}
	}
	return []string{"--udid", t.Udid}
}

func (a *Adapter) guardOpen(bundleID string) error {
	target, err := a.targetByResource(a.resource)
	if err != nil {
		return err
	}
	if len(target.AllowedApps) == 0 {
		return nil
	}
	if len(target.AllowedApps) == 1 && target.AllowedApps[0] == "*" {
		return nil
	}
	for _, app := range target.AllowedApps {
		if app == bundleID {
			return nil
		}
	}
	return proto.NewError(proto.BAD_REQUEST, "package "+bundleID+" is not in allowed_apps")
}

func (a *Adapter) appendCommandArgs(tool string, argv []string, clean map[string]json.RawMessage) ([]string, error) {
	switch tool {
	case "open":
		argv = append(argv, mustString(clean["bundle_id"]))
		// 真机 01-open-settings 把 --timeout 放在包名之后、--session 之前。
		if a.resource == decl.ResourceAndroidPhone {
			argv = append(argv, "--timeout", androidOpenTimeout)
		}
		// ios-device 钉住主成功录制 01 的 600000（34/60/70 用 180000，不一致）。
		if a.resource == decl.ResourceIOSDevice {
			argv = append(argv, "--timeout", iosOpenTimeout)
		}
	case "snapshot":
		argv = append(argv, "-i")
	case "get":
		argv = append(argv, "text", mustString(clean["ref"]))
	case "is":
		argv = append(argv, "visible", mustString(clean["selector"]))
	case "press":
		argv = append(argv, mustString(clean["ref"]), "--settle")
	case "fill":
		filled, err := fillTargetArg(clean)
		if err != nil {
			return nil, err
		}
		argv = append(argv, filled, mustString(clean["text"]))
	case "type":
		argv = append(argv, mustString(clean["text"]))
	case "scroll":
		argv = append(argv, mustString(clean["direction"]), mustNumber(clean["amount"]))
	case "back":
		argv = append(argv, "--in-app")
	case "wait":
		argv = append(argv, mustNumber(clean["ms"]))
	}
	return argv, nil
}

func fillTargetArg(clean map[string]json.RawMessage) (string, error) {
	_, hasRef := clean["ref"]
	_, hasSel := clean["selector"]
	if hasRef == hasSel {
		return "", proto.NewError(proto.BAD_REQUEST, "fill requires exactly one of ref or selector")
	}
	if hasRef {
		return mustString(clean["ref"]), nil
	}
	return mustString(clean["selector"]), nil
}

func rejectStaleSuccess(tool string, out []byte) error {
	var m struct {
		Success *bool `json:"success"`
		Data    *struct {
			Warning string `json:"warning"`
		} `json:"data"`
	}
	if json.Unmarshal(out, &m) != nil || m.Success == nil || !*m.Success || m.Data == nil {
		return nil
	}
	w := m.Data.Warning
	if w == "" {
		return nil
	}
	if tool == "get" && (strings.Contains(w, getExpiredWarning) || pinnedGetExpiredWarning.MatchString(w)) {
		return proto.NewError(proto.BAD_REQUEST, "ref 已过期需重新 snapshot")
	}
	if tool == "fill" && strings.Contains(w, fillNonEditableWarning) {
		return proto.NewError(proto.BAD_REQUEST, "目标不是输入框")
	}
	return nil
}
