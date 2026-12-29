// Package hostsvc manages user-level service definitions and host commands.
package hostsvc

import (
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// CommandRunner runs a host command once and returns its combined output.
type CommandRunner interface {
	Run(name string, args ...string) ([]byte, error)
}

// ExecCommandRunner invokes the system service manager without a shell.
type ExecCommandRunner struct{}

func (ExecCommandRunner) Run(name string, args ...string) ([]byte, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s: %w\n%s", strings.Join(append([]string{name}, args...), " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

const (
	GatewayServiceLabel = "com.zlxlabs.aru-gateway"
	NodeServiceLabel    = "com.zlxlabs.aru-node"
)

func LaunchAgentPath(home, label string) string {
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func NodeLaunchAgentPlist(aruPath, configPath, outLog, errLog string) []byte {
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

func writeGatewayDefinition(path, logPath string, def []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, def, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}
