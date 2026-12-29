package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
)

const (
	gatewayServiceLabel  = hostsvc.GatewayServiceLabel
	gatewayServiceName   = hostsvc.GatewayServiceName
	gatewayReadyTimeout  = 30 * time.Second
	gatewayReadyInterval = 250 * time.Millisecond
)

type upInstallHooks struct {
	goos       string
	homeDir    string
	uid        int
	executable string
	runner     hostsvc.CommandRunner
	now        func() time.Time
	wait       func(time.Duration)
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
		runner = hostsvc.ExecCommandRunner{}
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
		return logPath, hostsvc.InstallGatewayLaunchAgent(home, uid, absDataDir, args, runner)
	case "linux":
		home := hooks.homeDir
		if home == "" {
			home, err = os.UserHomeDir()
			if err != nil {
				return "", err
			}
		}
		return logPath, hostsvc.InstallGatewaySystemdUser(home, absDataDir, args, runner)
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
