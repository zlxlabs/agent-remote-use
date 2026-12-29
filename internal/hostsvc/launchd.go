package hostsvc

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const GatewayServiceLabel = "com.zlxlabs.aru-gateway"

func LaunchAgentPath(home, label string) string {
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func nodeLaunchAgentPlist(aruPath, configPath, outLog, errLog string) []byte {
	return launchAgentPlist(NodeServiceLabel, []string{aruPath, "node", "run", "--config", configPath}, outLog, errLog, true)
}

var legacyPlistEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func launchAgentPlist(label string, args []string, outLog, errLog string, legacyNode bool) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	writeValue := func(indent, value string) {
		b.WriteString(indent + "<string>")
		if legacyNode {
			// Existing node definitions use literal quotes in element text.
			b.WriteString(legacyPlistEscape.Replace(value))
		} else {
			_ = xml.EscapeText(&b, []byte(value)) // strings.Builder.Write never fails.
		}
		b.WriteString("</string>\n")
	}
	b.WriteString("\t<key>Label</key>\n")
	writeValue("\t", label)
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, arg := range args {
		writeValue("\t\t", arg)
	}
	b.WriteString("\t</array>\n\t<key>RunAtLoad</key>\n\t<true/>\n\t<key>KeepAlive</key>\n\t<true/>\n")
	b.WriteString("\t<key>StandardOutPath</key>\n")
	writeValue("\t", outLog)
	b.WriteString("\t<key>StandardErrorPath</key>\n")
	writeValue("\t", errLog)
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

func InstallGatewayLaunchAgent(home string, uid int, dataDir string, args []string, runner CommandRunner) error {
	definitionPath := LaunchAgentPath(home, GatewayServiceLabel)
	logPath := filepath.Join(dataDir, "logs", "gateway.log")
	definition := launchAgentPlist(GatewayServiceLabel, args, logPath, logPath, false)
	if err := writeGatewayDefinition(definitionPath, logPath, definition); err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", uid)
	out, err := runner.Run("launchctl", "list")
	if err != nil {
		return fmt.Errorf("list launchd services: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[len(fields)-1] == GatewayServiceLabel {
			if _, err := runner.Run("launchctl", "bootout", domain+"/"+GatewayServiceLabel); err != nil {
				return fmt.Errorf("bootout existing gateway service: %w", err)
			}
			break
		}
	}
	if _, err := runner.Run("launchctl", "bootstrap", domain, definitionPath); err != nil {
		return fmt.Errorf("bootstrap gateway service: %w", err)
	}
	return nil
}

// LaunchAgentPlist 生成 macOS LaunchAgent 定义（RunAtLoad + KeepAlive：
// 登录自启、进程退出即被 launchd 拉回）。stdout/stderr 经 StandardOutPath /
// StandardErrorPath 落到数据目录的 logs/ 下。
func LaunchAgentPlist(spec ServiceSpec) ([]byte, error) {
	if err := validateSpec("darwin", spec); err != nil {
		return nil, err
	}
	outLog, errLog := NodeLogPaths("darwin", spec.DataDir)
	return nodeLaunchAgentPlist(spec.ArUPath, spec.ConfigPath, outLog, errLog), nil
}

// installNodeServiceDarwin 装 LaunchAgent：~/Library/LaunchAgents/ 下写
// plist（0644），launchctl bootstrap gui/<uid> 拉起；替换时先 bootout 旧
// 实例再 bootstrap。Aqua 会话探测在写盘之前——SSH 会话下不产生任何副作用。
func installNodeServiceDarwin(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	if err := validateSpec("darwin", opts.spec()); err != nil {
		return nil, err
	}
	if err := validateDataDirHost(opts.DataDir); err != nil {
		return nil, err
	}
	home, err := opts.homeDir()
	if err != nil {
		return nil, err
	}
	runner := opts.runner()
	uid := opts.UID
	if uid == 0 {
		uid = os.Getuid()
	}
	plistPath := LaunchAgentPath(home, NodeServiceLabel)
	def, err := LaunchAgentPlist(opts.spec())
	if err != nil {
		return nil, err
	}
	unchanged, backup, err := snapshotServiceDefinition(plistPath, def)
	if err != nil {
		return nil, err
	}
	existed := backup.existed
	if unchanged {
		if opts.Restart {
			target := fmt.Sprintf("gui/%d/%s", uid, NodeServiceLabel)
			if _, err := runner.Run("launchctl", "kickstart", "-k", target); err != nil {
				return nil, fmt.Errorf("restart launchd service: %w", err)
			}
		}
		return &ServiceInstallResult{DefinitionPath: plistPath, Status: ServiceUnchanged}, nil
	}
	checkSession := opts.SessionKind
	if checkSession == nil {
		checkSession = darwinSessionKind
	}
	if err := checkSession(runner); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return nil, err
	}
	if err := mkdirNodeLogs(opts.DataDir); err != nil {
		return nil, err
	}
	if err := os.WriteFile(plistPath, def, 0o644); err != nil {
		return nil, err
	}
	if existed {
		target := fmt.Sprintf("gui/%d/%s", uid, NodeServiceLabel)
		if _, err := runner.Run("launchctl", "bootout", target); err != nil {
			loadErr := fmt.Errorf("unload existing launchd service before replace: %w", err)
			return nil, rollbackServiceDefinitionAfterFailure(plistPath, backup, loadErr)
		}
	}
	if _, err := runner.Run("launchctl", "bootstrap", fmt.Sprintf("gui/%d", uid), plistPath); err != nil {
		loadErr := fmt.Errorf("bootstrap launchd service: %w", err)
		// bootout 成功后旧服务已卸载；不恢复旧 plist，否则下次 join 会再次
		// bootout 一个未加载的服务并永远无法到达 bootstrap。
		return nil, rollbackServiceDefinitionAfterFailure(plistPath, serviceDefinitionBackup{}, loadErr)
	}
	return installResult(plistPath, existed), nil
}

func uninstallNodeServiceDarwin(opts ServiceUninstallOptions, runner CommandRunner) error {
	home := opts.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	path := LaunchAgentPath(home, NodeServiceLabel)
	exists, err := installedServiceDefinitionExists(path)
	if err != nil || !exists {
		return err
	}
	uid := opts.UID
	if uid == 0 {
		uid = os.Getuid()
	}
	if _, err := runner.Run("launchctl", "bootout", fmt.Sprintf("gui/%d", uid), path); err != nil {
		return fmt.Errorf("unload launchd service: %w", err)
	}
	return os.Remove(path)
}

// plistNode 是 plist dict 的平铺节点：key/value 是同级兄弟元素，「key 的
// 下一个节点是值」即 plist 语义；array 节点的直接 string 子元素收进 Strings。
type plistNode struct {
	XMLName xml.Name
	Text    string   `xml:",chardata"`
	Strings []string `xml:"string"`
}

type launchAgentDoc struct {
	Dict struct {
		Nodes []plistNode `xml:",any"`
	} `xml:"dict"`
}

// parseLaunchAgentConfigPath 从 LaunchAgent plist 的 ProgramArguments 取
// --config 的下一个元素；xml.Unmarshal 同时完成 &amp; 等实体的反转义。
func parseLaunchAgentConfigPath(def []byte) (string, error) {
	var doc launchAgentDoc
	if err := xml.Unmarshal(def, &doc); err != nil {
		return "", fmt.Errorf("launch agent plist is not valid xml: %w", err)
	}
	nodes := doc.Dict.Nodes
	for i, n := range nodes {
		if n.XMLName.Local != "key" || n.Text != "ProgramArguments" {
			continue
		}
		if i+1 >= len(nodes) || nodes[i+1].XMLName.Local != "array" {
			return "", errors.New("plist has no array value after key ProgramArguments")
		}
		args := nodes[i+1].Strings
		for j, a := range args {
			if a != "--config" {
				continue
			}
			if j+1 >= len(args) {
				return "", errors.New("plist ProgramArguments has no value after --config")
			}
			return args[j+1], nil
		}
		return "", errors.New("plist ProgramArguments has no --config argument")
	}
	return "", errors.New("plist has no ProgramArguments key")
}

// DarwinSessionKindFromManagerName 检查 launchctl managername 的 stdout。此处不加
// 构建标签，使 Linux 测试也能验证真实 producer 字节。
func DarwinSessionKindFromManagerName(out []byte) error {
	manager := strings.TrimSpace(string(out))
	if manager == "Aqua" {
		return nil
	}
	return fmt.Errorf("service-install-requires-gui-session: launchd manager is %q, not the Aqua graphical session; run 'aru join' in a terminal inside the graphical session, or pass --no-service and run 'aru node run --config' manually", manager)
}

// LaunchAgentActive checks the per-user launchd job without changing its state.
func LaunchAgentActive(runner CommandRunner, uid, label string) bool {
	_, err := runner.Run("launchctl", "print", "gui/"+uid+"/"+label)
	return err == nil
}

func darwinSessionKind(runner CommandRunner) error {
	switch runtime.GOOS {
	case "windows":
		return errors.New("session probe is darwin-only; windows install does not call it")
	case "darwin":
		out, err := runner.Run("launchctl", "managername")
		if err != nil {
			return fmt.Errorf("service-install-requires-gui-session: launchctl managername failed: %w", err)
		}
		return DarwinSessionKindFromManagerName(out)
	default:
		return errors.New("session probe is darwin-only; systemd install does not call it")
	}
}
