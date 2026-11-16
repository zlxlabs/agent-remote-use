package agentdevice

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// ConfigFile 是节点数据目录下的 agentdevice 配置文件：存在时该设备的
// agentdevice 资源由本适配器提供；不存在时行为与没有本适配器一致。
const ConfigFile = "agentdevice.json"

// PinnedVersion 是钉死的上游 CLI 版本：Start 里 `--version` 输出必须逐字等于
// 它，否则按工具不可用拒绝（设计锁定决策：升级须重录 testdata 后人工改钉）。
// 版本不是运营者可选项，所以不进配置文件；唯一消费者是 Start。
const PinnedVersion = "0.21.37"

// Config 是 agentdevice.json 的形状。Bin/Udid/StateDir/ClaimsDir 均必填：
// Bin 是 CLI 绝对路径（exec 语义，不经 shell）；Udid 是运营者预配的固定
// 模拟器；StateDir 同时作为 `--state-dir` 与 AGENT_DEVICE_HOME；ClaimsDir
// 作为 AGENT_DEVICE_CLAIMS_DIR。两个目录都指向节点配置的专属目录
// （设计要点 1），分开声明是因为录制里它们是两个独立路径，没有派生规则。
type Config struct {
	Bin       string `json:"bin"`
	Udid      string `json:"udid"`
	StateDir  string `json:"state_dir"`
	ClaimsDir string `json:"claims_dir"`
}

// LoadConfig 读取并校验节点数据目录下的 agentdevice.json。文件不存在返回
// (nil, nil)，表示本设备不启用 agentdevice。解析失败、字段未知、非绝对
// 路径、udid 缺失一律报错（fail fast），不静默降级。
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
	if cfg.Udid == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" udid is required")
	}
	return &cfg, nil
}
