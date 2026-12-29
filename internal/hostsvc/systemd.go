package hostsvc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

const GatewayServiceName = "aru-gateway.service"

func SystemdUserUnitPath(home, unit string) string {
	return filepath.Join(home, ".config", "systemd", "user", unit)
}

// nodeSystemdUnit renders the legacy node definition. Do not apply the gateway's
// escaping to node definitions: the on-disk bytes are used to detect replacement.
func nodeSystemdUnit(aruPath, configPath, outLog, errLog string) ([]byte, error) {
	return systemdUserUnit([]string{aruPath, "node", "run", "--config", configPath}, outLog, errLog, true)
}

func GatewaySystemdUserUnit(args []string, logPath string) ([]byte, error) {
	return systemdUserUnit(args, logPath, logPath, false)
}

func systemdUserUnit(args []string, outLog, errLog string, legacyNode bool) ([]byte, error) {
	encoded := make([]string, len(args))
	for i, arg := range args {
		if legacyNode {
			// Node only surrounds the executable and config path with quotes.
			if i == 0 || i == len(args)-1 {
				arg = `"` + arg + `"`
			}
		} else {
			if strings.ContainsAny(arg, "\r\n\x00") {
				return nil, fmt.Errorf("systemd argument contains a line break or NUL")
			}
			arg = `"` + systemdArgEscape.Replace(arg) + `"`
		}
		encoded[i] = arg
	}
	description, startLimit, restart := "aru device node", "", "always"
	if !legacyNode {
		if strings.IndexFunc(outLog, unicode.IsSpace) >= 0 || strings.ContainsRune(outLog, '\x00') {
			return nil, fmt.Errorf("systemd log path must not contain whitespace or NUL: %q", outLog)
		}
		outLog = strings.ReplaceAll(outLog, "%", "%%")
		errLog = outLog
		// A fixed listen address may appear late after login.
		description, startLimit, restart = "aru gateway", "StartLimitIntervalSec=0\n", "on-failure"
	}
	return fmt.Appendf(nil, `[Unit]
Description=%s
%s
[Service]
ExecStart=%s
Restart=%s
RestartSec=5
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, description, startLimit, strings.Join(encoded, " "), restart, outLog, errLog), nil
}

var systemdArgEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%")

func InstallGatewaySystemdUser(home, dataDir string, args []string, runner CommandRunner) error {
	definitionPath := SystemdUserUnitPath(home, GatewayServiceName)
	logPath := filepath.Join(dataDir, "logs", "gateway.log")
	definition, err := GatewaySystemdUserUnit(args, logPath)
	if err != nil {
		return err
	}
	_, statErr := os.Stat(definitionPath)
	existed := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return statErr
	}
	if err := writeGatewayDefinition(definitionPath, logPath, definition); err != nil {
		return err
	}
	if _, err := runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("reload user systemd units: %w", err)
	}
	if existed {
		if _, err := runner.Run("systemctl", "--user", "restart", GatewayServiceName); err != nil {
			return fmt.Errorf("restart gateway service: %w", err)
		}
		return nil
	}
	if _, err := runner.Run("systemctl", "--user", "enable", "--now", GatewayServiceName); err != nil {
		return fmt.Errorf("enable and start gateway service: %w", err)
	}
	return nil
}

// SystemdUnit 生成 systemd user unit：enable --now 即登录自启（user 实例的
// default.target 随用户会话起）；Restart=always 对应 LaunchAgent 的
// KeepAlive；stdout/stderr 用 append: 落到数据目录日志。ExecStart 的两个
// 路径加引号以容忍路径中的空格（append: 路径不支持引号，缺省数据目录不含
// 空格）。
func SystemdUnit(spec ServiceSpec) ([]byte, error) {
	if err := validateSpec("linux", spec); err != nil {
		return nil, err
	}
	outLog, errLog := NodeLogPaths("linux", spec.DataDir)
	return nodeSystemdUnit(spec.ArUPath, spec.ConfigPath, outLog, errLog)
}

// installNodeServiceSystemd 装 systemd user unit：~/.config/systemd/user/ 下
// 写 unit（0644），daemon-reload 后 enable --now（首次）或 restart（替换；
// enable 状态在替换时保持，无需重跑）。
func installNodeServiceSystemd(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	if err := validateSpec("linux", opts.spec()); err != nil {
		return nil, err
	}
	if err := validateDataDirHost(opts.DataDir); err != nil {
		return nil, err
	}
	home, err := opts.homeDir()
	if err != nil {
		return nil, err
	}
	unitPath := SystemdUserUnitPath(home, NodeSystemdUnitName)
	def, err := SystemdUnit(opts.spec())
	if err != nil {
		return nil, err
	}
	unchanged, backup, err := snapshotServiceDefinition(unitPath, def)
	if err != nil {
		return nil, err
	}
	existed := backup.existed
	if unchanged {
		if opts.Restart {
			if _, err := opts.runner().Run("systemctl", "--user", "restart", NodeSystemdUnitName); err != nil {
				return nil, fmt.Errorf("restart systemd user service: %w", err)
			}
		}
		return &ServiceInstallResult{DefinitionPath: unitPath, Status: ServiceUnchanged}, nil
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return nil, err
	}
	if err := mkdirNodeLogs(opts.DataDir); err != nil {
		return nil, err
	}
	if err := os.WriteFile(unitPath, def, 0o644); err != nil {
		return nil, err
	}
	runner := opts.runner()
	if _, err := runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
		loadErr := fmt.Errorf("systemctl --user failed (no systemd user session?): %w", err)
		return nil, rollbackServiceDefinitionAfterFailure(unitPath, backup, loadErr)
	}
	if existed {
		if _, err := runner.Run("systemctl", "--user", "restart", NodeSystemdUnitName); err != nil {
			loadErr := fmt.Errorf("restart systemd user service: %w", err)
			return nil, rollbackServiceDefinitionAfterFailure(unitPath, backup, loadErr)
		}
	} else {
		if _, err := runner.Run("systemctl", "--user", "enable", "--now", NodeSystemdUnitName); err != nil {
			loadErr := fmt.Errorf("enable systemd user service: %w", err)
			return nil, rollbackServiceDefinitionAfterFailure(unitPath, backup, loadErr)
		}
	}
	return installResult(unitPath, existed), nil
}

func uninstallNodeServiceSystemd(opts ServiceUninstallOptions, runner CommandRunner) error {
	home := opts.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	path := SystemdUserUnitPath(home, NodeSystemdUnitName)
	exists, err := installedServiceDefinitionExists(path)
	if err != nil || !exists {
		return err
	}
	if _, err := runner.Run("systemctl", "--user", "disable", "--now", NodeSystemdUnitName); err != nil {
		return fmt.Errorf("stop and disable systemd user service: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if _, err := runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd user units: %w", err)
	}
	return nil
}

// parseConfigArgFromAction 取 `--config "<路径>"` 中双引号包裹的值；
// SystemdUnit 生成器保证这个形状，缺失或未闭合按坏
// 定义报错。
func parseConfigArgFromAction(action string) (string, error) {
	const marker = `--config "`
	idx := strings.Index(action, marker)
	if idx < 0 {
		return "", fmt.Errorf("service action %q has no %s<absolute path>\"", action, marker)
	}
	rest := action[idx+len(marker):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return "", fmt.Errorf("service action %q has an unterminated --config value", action)
	}
	return rest[:end], nil
}

// SystemdUserUnitActive checks the service in the current user's systemd manager.
func SystemdUserUnitActive(runner CommandRunner, unit string) bool {
	_, err := runner.Run("systemctl", "--user", "is-active", unit)
	return err == nil
}

func parseSystemdUnitConfigPath(def []byte) (string, error) {
	for _, line := range strings.Split(string(def), "\n") {
		if rest, ok := strings.CutPrefix(line, "ExecStart="); ok {
			return parseConfigArgFromAction(rest)
		}
	}
	return "", errors.New("unit has no ExecStart line")
}
