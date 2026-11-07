package cua

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// ConfigFile 是节点数据目录下的桌面后端选择文件：存在时该设备的 desktop
// 资源由 cua 提供，agent-desktop 不挂载；不存在时行为与没有本适配器一致。
// 不允许两个后端靠挂载顺序或二进制是否存在竞争，也没有 cua 失败退回
// agent-desktop 的路径。
const ConfigFile = "cua.json"

// Config 是 cua.json 的形状。Bin 必须是绝对路径；Socket 是可选的本机端点
// （Unix socket 或 Windows named pipe 路径），为空时用守护进程默认端点；
// Version 用于健康检查与 `--version` 输出比对。
type Config struct {
	Bin     string `json:"bin"`
	Socket  string `json:"socket,omitempty"`
	Version string `json:"version"`
}

// LoadConfig 读取并校验节点数据目录下的 cua.json。文件不存在返回
// (nil, nil)，表示本设备不启用 cua。解析失败、字段未知、bin 非绝对路径、
// version 缺失一律报错（fail fast），不静默降级。
func LoadConfig(dataDir string) (*Config, error) {
	if dataDir == "" {
		return nil, nil
	}
	b, err := os.ReadFile(filepath.Join(dataDir, ConfigFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read cua config: %w", err)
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
	if !filepath.IsAbs(cfg.Bin) {
		return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" bin must be an absolute path")
	}
	if cfg.Version == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, ConfigFile+" version is required")
	}
	return &cfg, nil
}
