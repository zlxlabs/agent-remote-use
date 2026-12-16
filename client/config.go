// 本机配置解析（契约 m1-contract.md §4）：config.json 的读取与
// 命令行标志 > 环境变量 > config.json 的优先级合并。CLI（RunCLI）与
// MCP（aru mcp op，同样经 RunCLI 构造 Env）共用 resolveConn 这一个入口。
package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// configModeTooOpen 是 config.json / token_file 权限过宽时的错误码。
// 只在客户端本地报、不进任何协议响应，故定义在使用点而非 proto
// 错误码表（proto/errors.go 面向跨进程契约）。
const configModeTooOpen = "config-file-mode-too-open"

// ConfigFile 是 config.json 的盘上形状；令牌本体不进此文件，
// 只允许 token_file 指针，未知字段在解析时报错。
type ConfigFile struct {
	Gateway    string `json:"gateway"`
	GatewayPin string `json:"gateway_pin"`
	TokenFile  string `json:"token_file"`
}

// configFilePath 返回 config.json 的路径：XDG_CONFIG_HOME 优先；
// Windows 上缺省落在 %APPDATA%\aru\config.json；其余为 ~/.config。
func configFilePath() (string, error) {
	return ConfigFilePathFor(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

// ConfigFilePath returns the connection configuration path used by all commands.
func ConfigFilePath() (string, error) {
	return configFilePath()
}

// ConfigFilePathFor applies the same path rule with an explicit platform and environment.
func ConfigFilePathFor(goos string, getenv func(string) string, userHomeDir func() (string, error)) (string, error) {
	if x := getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "aru", "config.json"), nil
	}
	if goos == "windows" {
		if appdata := getenv("APPDATA"); appdata != "" {
			return filepath.Join(appdata, "aru", "config.json"), nil
		}
	}
	home, err := userHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "aru", "config.json"), nil
}

// checkPrivateMode 拒绝 group/other 位非零的文件（POSIX 位语义）；
// Windows 没有 POSIX 权限位，读取侧跳过（由 M1c-2 写出方负责收权）。
// 错误信息只含路径与权限位，不含文件内容。
func checkPrivateMode(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return proto.NewError(proto.BAD_REQUEST, fmt.Sprintf(
			"%s: %s is readable by group/other (mode %04o); fix with `chmod 600 %s`",
			configModeTooOpen, path, perm, path))
	}
	return nil
}

// loadConfigFile 读取并解析 config.json；文件不存在返回 (nil, nil)
// ——视为未配置，与现行无配置行为一致。存在即全量校验：权限、JSON
// 形状（未知字段、格式错误、尾随内容都报错）。
func loadConfigFile(path string) (*ConfigFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if err := checkPrivateMode(path); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cf ConfigFile
	if err := dec.Decode(&cf); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "invalid "+path+": "+err.Error())
	}
	if err := dec.Decode(&struct{}{}); err == nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "invalid "+path+": trailing content after JSON object")
	} else if !errors.Is(err, io.EOF) {
		// 尾随垃圾本身格式坏或含未知字段：报它自己的错，不静默忽略。
		return nil, proto.NewError(proto.BAD_REQUEST, "invalid "+path+": "+err.Error())
	}
	return &cf, nil
}

// readTokenFile 读取令牌本体并 trim 首尾空白。config.json 指定了
// token_file 而文件缺失或权限过宽都是配置错误，fail fast；错误信息
// 只含路径，令牌内容不进任何错误或日志。
func readTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", proto.NewError(proto.BAD_REQUEST, "cannot read token_file "+path+": "+err.Error())
	}
	if err := checkPrivateMode(path); err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// resolveConn 按 命令行标志 > 环境变量 > config.json 合并三个连接字段。
// 懒加载：gateway 与 token 这两个必需字段经 flag/env 补齐后不读盘上配置
// ——显式给了连接目标时，config.json（含其 pin）整体不参与，也避免测试
// 进程读到开发机真实配置；任一必需字段缺失才读（读则全量校验）。
func resolveConn(flagGateway, flagToken, flagPin string) (gateway, token, pin string, err error) {
	return resolveConnFor(flagGateway, flagToken, flagPin, runtime.GOOS, os.Getenv, os.UserHomeDir)
}

func resolveConnFor(flagGateway, flagToken, flagPin, goos string, getenv func(string) string, userHomeDir func() (string, error)) (gateway, token, pin string, err error) {
	gateway, token, pin = flagGateway, flagToken, flagPin
	if gateway == "" {
		gateway = getenv("ARU_GATEWAY")
	}
	if token == "" {
		token = getenv("ARU_TOKEN")
	}
	if pin == "" {
		pin = getenv("ARU_GATEWAY_PIN")
	}
	if gateway != "" && token != "" {
		return gateway, token, pin, nil
	}
	path, err := ConfigFilePathFor(goos, getenv, userHomeDir)
	if err != nil {
		return "", "", "", err
	}
	cf, err := loadConfigFile(path)
	if err != nil {
		return "", "", "", err
	}
	if cf != nil && gateway == "" {
		gateway = cf.Gateway
	}
	if cf != nil && pin == "" {
		pin = cf.GatewayPin
	}
	if cf != nil && token == "" && cf.TokenFile != "" {
		tf := cf.TokenFile
		// 相对路径以 config.json 所在目录为基准；M1c-2 写出绝对路径时不变。
		if !filepath.IsAbs(tf) {
			tf = filepath.Join(filepath.Dir(path), tf)
		}
		token, err = readTokenFile(tf)
		if err != nil {
			return "", "", "", err
		}
	}
	var missing []string
	if gateway == "" {
		missing = append(missing, "gateway (ARU_GATEWAY)")
	}
	if token == "" {
		missing = append(missing, "token (ARU_TOKEN)")
	}
	if len(missing) > 0 {
		return "", "", "", proto.NewError(proto.BAD_REQUEST, "client-config-missing: missing "+strings.Join(missing, ", ")+"; checked "+path)
	}
	return gateway, token, pin, nil
}
