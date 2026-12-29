package hostsvc

import (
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

// NodeSystemdUnit renders the legacy node definition. Do not apply the gateway's
// escaping to node definitions: the on-disk bytes are used to detect replacement.
func NodeSystemdUnit(aruPath, configPath, outLog, errLog string) ([]byte, error) {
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
