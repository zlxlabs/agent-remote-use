package agentdevice

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// ConfigFile 是节点数据目录下的 agentdevice 配置文件：存在时该设备的
// agentdevice 适配器按 targets 挂资源；不存在时行为与没有本适配器一致。
const ConfigFile = "agentdevice.json"

// PinnedVersion 是钉死的上游 CLI 版本：Start 里 `--version` 输出必须逐字等于
// 它，否则按工具不可用拒绝（设计锁定决策：升级须重录 testdata 后人工改钉）。
// 版本不是运营者可选项，所以不进配置文件；唯一消费者是 Start。
const PinnedVersion = "0.21.37"

const (
	platformIOS     = "ios"
	platformAndroid = "android"
)

// iosTeamIDRe 是 Apple Team ID 形状：10 位大写字母数字（录制值 YLZ2C6U7CH）。
var iosTeamIDRe = regexp.MustCompile(`^[A-Z0-9]{10}$`)

// Target 是一份 daemon 下的一台设备：resource 是对外资源名，platform 决定
// 用 udid 还是 serial。ios 必须有 udid、不得有 serial；ios-sim 不得有
// allowed_apps/签名变量，ios-device（USB 真机）必须有非空 allowed_apps 与
// 10 位 ios_team_id、可选 ios_bundle_id。android 必须有 serial、不得有
// udid/ios_*；android-phone 还必须有非空 allowed_apps（每项过包名正则，
// 或唯一元素 "*" 表示全放开）。
type Target struct {
	Resource    string   `json:"resource"`
	Platform    string   `json:"platform"`
	Udid        string   `json:"udid,omitempty"`
	Serial      string   `json:"serial,omitempty"`
	AllowedApps []string `json:"allowed_apps,omitempty"`
	IosTeamID   string   `json:"ios_team_id,omitempty"`
	IosBundleID string   `json:"ios_bundle_id,omitempty"`
}

// Config 是 agentdevice.json 的形状。Bin/StateDir/ClaimsDir 均必填绝对路径：
// Bin 是 CLI 绝对路径（exec 语义，不经 shell）；StateDir 同时作为
// `--state-dir` 与 AGENT_DEVICE_HOME；ClaimsDir 作为 AGENT_DEVICE_CLAIMS_DIR。
// 两个目录都指向节点配置的专属目录（设计要点 1），分开声明是因为录制里它们
// 是两个独立路径，没有派生规则。Targets 非空，一份 daemon 服务全部 target。
type Config struct {
	Bin       string   `json:"bin"`
	StateDir  string   `json:"state_dir"`
	ClaimsDir string   `json:"claims_dir"`
	Targets   []Target `json:"targets"`
}

// LoadConfig 读取并校验节点数据目录下的 agentdevice.json。文件不存在返回
// (nil, nil)，表示本设备不启用 agentdevice。解析失败、字段未知、非绝对
// 路径、旧单设备形状（顶层 udid）、空 targets、未声明/重复 resource、
// platform/resource 不配对、android 缺 serial 或带 udid、android-phone
// 缺 allowed_apps，一律报错（fail fast），不静默降级、不做兼容读取。
func LoadConfig(dataDir string) (*Config, error) {
	if dataDir == "" {
		return nil, nil
	}
	b, err := os.ReadFile(filepath.Join(dataDir, ConfigFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read agentdevice config: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "decode "+ConfigFile+": "+err.Error())
	}
	if _, ok := raw["udid"]; ok {
		return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" uses the old single-device shape with top-level udid; migrate to {bin, state_dir, claims_dir, targets:[{resource, platform, udid}]}")
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "decode "+ConfigFile+": "+err.Error())
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" has trailing JSON")
	}
	for _, f := range []struct{ name, value string }{
		{"bin", cfg.Bin}, {"state_dir", cfg.StateDir}, {"claims_dir", cfg.ClaimsDir},
	} {
		if !filepath.IsAbs(f.value) {
			return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" "+f.name+" must be an absolute path")
		}
	}
	if len(cfg.Targets) == 0 {
		return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" targets must not be empty")
	}
	var rawTargets []json.RawMessage
	if err := json.Unmarshal(raw["targets"], &rawTargets); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" targets must be an array")
	}
	if len(rawTargets) != len(cfg.Targets) {
		return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" targets shape is inconsistent")
	}
	seen := make(map[string]bool, len(cfg.Targets))
	for i, t := range cfg.Targets {
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(rawTargets[i], &keys); err != nil {
			return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" targets["+strconv.Itoa(i)+"] is not an object")
		}
		if err := validateTarget(t, keys); err != nil {
			return nil, err
		}
		if seen[t.Resource] {
			return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" duplicate resource "+t.Resource)
		}
		seen[t.Resource] = true
	}
	return &cfg, nil
}

func validateTarget(t Target, keys map[string]json.RawMessage) error {
	if t.Resource == "" {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" target resource is required")
	}
	if !decl.KnownResource(t.Resource) {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" resource "+t.Resource+" is not a declared agentdevice resource")
	}
	if t.Platform == "" {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" target platform is required")
	}
	wantPlat := platformForResource(t.Resource)
	if wantPlat != "" && t.Platform != wantPlat {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" resource "+t.Resource+" requires platform "+wantPlat)
	}
	switch t.Platform {
	case platformIOS:
		return validateIOSTarget(t, keys)
	case platformAndroid:
		return validateAndroidTarget(t, keys)
	default:
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" unsupported platform "+t.Platform)
	}
}

func platformForResource(resource string) string {
	switch resource {
	case decl.ResourceIOSSim, decl.ResourceIOSDevice:
		return platformIOS
	case decl.ResourceAndroidEmu, decl.ResourceAndroidPhone:
		return platformAndroid
	default:
		return ""
	}
}

func validateIOSTarget(t Target, keys map[string]json.RawMessage) error {
	if _, ok := keys["serial"]; ok {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" ios target must not have serial")
	}
	if t.Udid == "" {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" ios target udid is required")
	}
	if t.Resource != decl.ResourceIOSDevice {
		// ios-sim：不放开 allowed_apps 与签名变量（锁定决策 2，fail fast）。
		if _, ok := keys["allowed_apps"]; ok {
			return proto.NewError(proto.BAD_REQUEST, ConfigFile+" ios target must not have allowed_apps")
		}
		if _, ok := keys["ios_team_id"]; ok {
			return proto.NewError(proto.BAD_REQUEST, ConfigFile+" ios-sim target must not have ios_team_id")
		}
		if _, ok := keys["ios_bundle_id"]; ok {
			return proto.NewError(proto.BAD_REQUEST, ConfigFile+" ios-sim target must not have ios_bundle_id")
		}
		return nil
	}
	// ios-device：allowed_apps 与签名三元组全部必填校验（锁定决策 2）。
	if _, ok := keys["allowed_apps"]; !ok || len(t.AllowedApps) == 0 {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" ios-device target allowed_apps is required and must not be empty")
	}
	if err := validateAllowedApps(t); err != nil {
		return err
	}
	if !iosTeamIDRe.MatchString(t.IosTeamID) {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" ios-device target ios_team_id is required and must be a 10-character uppercase alphanumeric Team ID")
	}
	if t.IosBundleID != "" && !bundleIDRe.MatchString(t.IosBundleID) {
		return proto.NewError(proto.BAD_REQUEST, ConfigFile+" ios-device target ios_bundle_id must be a reverse-DNS bundle id like com.apple.Preferences")
	}
	return nil
}
