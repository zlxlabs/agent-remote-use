package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/node"
)

const (
	gatewayServiceLabel  = "com.zlxlabs.aru-gateway"
	gatewayServiceName   = "aru-gateway.service"
	gatewayReadyTimeout  = 30 * time.Second
	gatewayReadyInterval = 250 * time.Millisecond
)

type upInstallHooks struct {
	goos       string
	homeDir    string
	uid        int
	executable string
	runner     node.CommandRunner
	now        func() time.Time
	wait       func(time.Duration)
}

type upExecCommandRunner struct{}

func (upExecCommandRunner) Run(name string, args ...string) ([]byte, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s: %w\n%s", strings.Join(append([]string{name}, args...), " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func installUpGatewayService(dataDir string, hooks upInstallHooks) (string, error) {
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	executable := hooks.executable
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return "", err
	}
	listen, err := readControlListenFile(filepath.Join(absDataDir, "listen.json"))
	if err != nil {
		return "", err
	}
	args := gatewayServiceArgs(executable, listen.Listen, absDataDir)
	goos := hooks.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	runner := hooks.runner
	if runner == nil {
		runner = upExecCommandRunner{}
	}
	logPath := filepath.Join(absDataDir, "logs", "gateway.log")
	switch goos {
	case "darwin":
		home := hooks.homeDir
		if home == "" {
			home, err = os.UserHomeDir()
			if err != nil {
				return "", err
			}
		}
		uid := hooks.uid
		if uid == 0 {
			currentUser, err := user.Current()
			if err != nil {
				return "", err
			}
			uid, err = strconv.Atoi(currentUser.Uid)
			if err != nil {
				return "", err
			}
		}
		return logPath, installUpLaunchAgent(home, uid, absDataDir, args, runner)
	case "linux":
		home := hooks.homeDir
		if home == "" {
			home, err = os.UserHomeDir()
			if err != nil {
				return "", err
			}
		}
		return logPath, installUpSystemdUser(home, absDataDir, args, runner)
	case "windows":
		return "", errors.New("aru up is not supported on Windows control hosts")
	default:
		return "", fmt.Errorf("aru up --install is not supported on %s", goos)
	}
}

func gatewayServiceArgs(executable string, listens []string, dataDir string) []string {
	args := []string{executable, "gateway", "run", "--tls"}
	for _, listen := range listens {
		args = append(args, "--listen", listen)
	}
	return append(args, "--data-dir", dataDir)
}

func installUpLaunchAgent(home string, uid int, dataDir string, args []string, runner node.CommandRunner) error {
	definitionPath := filepath.Join(home, "Library", "LaunchAgents", gatewayServiceLabel+".plist")
	logPath := filepath.Join(dataDir, "logs", "gateway.log")
	definition, err := gatewayLaunchAgentPlist(args, logPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(definitionPath), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(definitionPath, definition, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(definitionPath, 0o600); err != nil {
		return err
	}
	target := fmt.Sprintf("gui/%d/%s", uid, gatewayServiceLabel)
	loaded, err := launchAgentLoaded(runner, gatewayServiceLabel)
	if err != nil {
		return err
	}
	if loaded {
		if _, err := runner.Run("launchctl", "bootout", target); err != nil {
			return fmt.Errorf("bootout existing gateway service: %w", err)
		}
	}
	if _, err := runner.Run("launchctl", "bootstrap", fmt.Sprintf("gui/%d", uid), definitionPath); err != nil {
		return fmt.Errorf("bootstrap gateway service: %w", err)
	}
	return nil
}

func launchAgentLoaded(runner node.CommandRunner, label string) (bool, error) {
	out, err := runner.Run("launchctl", "list")
	if err != nil {
		return false, fmt.Errorf("list launchd services: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[len(fields)-1] == label {
			return true, nil
		}
	}
	return false, nil
}

func gatewayLaunchAgentPlist(args []string, logPath string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n<dict>\n")
	writePlistString := func(key, value string) error {
		b.WriteString("\t<key>")
		if err := xml.EscapeText(&b, []byte(key)); err != nil {
			return err
		}
		b.WriteString("</key>\n\t<string>")
		if err := xml.EscapeText(&b, []byte(value)); err != nil {
			return err
		}
		b.WriteString("</string>\n")
		return nil
	}
	b.WriteString("\t<key>Label</key>\n\t<string>" + gatewayServiceLabel + "</string>\n\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, arg := range args {
		b.WriteString("\t\t<string>")
		if err := xml.EscapeText(&b, []byte(arg)); err != nil {
			return nil, err
		}
		b.WriteString("</string>\n")
	}
	b.WriteString("\t</array>\n\t<key>RunAtLoad</key>\n\t<true/>\n\t<key>KeepAlive</key>\n\t<true/>\n")
	if err := writePlistString("StandardOutPath", logPath); err != nil {
		return nil, err
	}
	if err := writePlistString("StandardErrorPath", logPath); err != nil {
		return nil, err
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes(), nil
}

func installUpSystemdUser(home, dataDir string, args []string, runner node.CommandRunner) error {
	definitionPath := filepath.Join(home, ".config", "systemd", "user", gatewayServiceName)
	logPath := filepath.Join(dataDir, "logs", "gateway.log")
	definition, err := gatewaySystemdUserUnit(args, logPath)
	if err != nil {
		return err
	}
	_, statErr := os.Stat(definitionPath)
	existed := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return statErr
	}
	if err := os.MkdirAll(filepath.Dir(definitionPath), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(definitionPath, definition, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(definitionPath, 0o600); err != nil {
		return err
	}
	if _, err := runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("reload user systemd units: %w", err)
	}
	if existed {
		if _, err := runner.Run("systemctl", "--user", "restart", gatewayServiceName); err != nil {
			return fmt.Errorf("restart gateway service: %w", err)
		}
		return nil
	}
	if _, err := runner.Run("systemctl", "--user", "enable", "--now", gatewayServiceName); err != nil {
		return fmt.Errorf("enable and start gateway service: %w", err)
	}
	return nil
}

func gatewaySystemdUserUnit(args []string, logPath string) ([]byte, error) {
	quoted := make([]string, len(args))
	for i, arg := range args {
		value, err := systemdQuote(arg)
		if err != nil {
			return nil, err
		}
		quoted[i] = value
	}
	if strings.IndexFunc(logPath, unicode.IsSpace) >= 0 || strings.ContainsRune(logPath, '\x00') {
		return nil, fmt.Errorf("systemd log path must not contain whitespace or NUL: %q", logPath)
	}
	output := "append:" + strings.ReplaceAll(logPath, "%", "%%")
	// A fixed listen address may appear late after login; do not exhaust the start limit.
	definition := "[Unit]\nDescription=aru gateway\nStartLimitIntervalSec=0\n\n[Service]\nExecStart=" + strings.Join(quoted, " ") +
		"\nRestart=on-failure\nRestartSec=5" +
		"\nStandardOutput=" + output + "\nStandardError=" + output + "\n\n[Install]\nWantedBy=default.target\n"
	return []byte(definition), nil
}

func systemdQuote(value string) (string, error) {
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("systemd argument contains a line break or NUL")
	}
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\"", "\\\"")
	value = strings.ReplaceAll(value, "%", "%%")
	return "\"" + value + "\"", nil
}

func waitUpGatewayReady(config controlConfigFile, logPath string, hooks upInstallHooks) error {
	tokenPath := resolvedTokenPath("", config.TokenFile)
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		return fmt.Errorf("gateway agent token file %s is empty", tokenPath)
	}
	httpClient, err := tlspin.PinnedHTTPClient(config.Gateway, config.GatewayPin, 2*time.Second)
	if err != nil {
		return err
	}
	now := hooks.now
	if now == nil {
		now = time.Now
	}
	wait := hooks.wait
	if wait == nil {
		wait = time.Sleep
	}
	deadline := now().Add(gatewayReadyTimeout)
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(config.Gateway, "/")+"/v1/status", nil)
		if requestErr != nil {
			cancel()
			return requestErr
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, requestErr := httpClient.Do(request)
		if requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices {
				cancel()
				return nil
			}
		}
		cancel()
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return fmt.Errorf("gateway-service-not-ready: gateway did not become ready within %s; service logs: %s", gatewayReadyTimeout, logPath)
		}
		pause := gatewayReadyInterval
		if remaining < pause {
			pause = remaining
		}
		wait(pause)
	}
}
