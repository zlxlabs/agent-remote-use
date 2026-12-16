package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const pairPollInterval = time.Second
const pairOnlineTimeout = 60 * time.Second

type pairingInfo struct {
	PairingID         string   `json:"pairing_id"`
	State             string   `json:"state"`
	DeviceName        string   `json:"device_name"`
	Platform          string   `json:"platform"`
	OfferedResources  []string `json:"offered_resources"`
	ReplaceDevice     string   `json:"replace_device"`
	CredentialCurrent *bool    `json:"credential_current"`
	DeviceStatus      *string  `json:"device_status"`
}

type pairingListResponse struct {
	Pairings []pairingInfo `json:"pairings"`
}

type pairingCreateResponse struct {
	PairingID string `json:"pairing_id"`
	Secret    string `json:"secret"`
	ExpiresAt int64  `json:"expires_at"`
}

func runPair(args []string) int {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "gateway data directory (default per-OS)")
	replaceDevice := fs.String("replace", "", "explicitly replace credentials for an existing device")
	if code := parseOrHelp(fs, "pair", "Create a device invitation and confirm pending pairings.", args); code >= 0 {
		return code
	}
	if runtime.GOOS == "windows" {
		fmt.Fprintln(os.Stderr, "aru pair is not supported on Windows control hosts")
		return 2
	}
	dir := *dataDir
	if dir == "" {
		var err error
		dir, err = defaultGatewayDataDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
	}
	configPath, err := client.ConfigFilePath()
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	config, exists, err := readControlConfig(configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if !exists {
		fmt.Fprintln(os.Stderr, "run `aru up` before `aru pair`")
		return 1
	}
	listen, err := readControlListenFile(filepath.Join(dir, "listen.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	adminBytes, err := os.ReadFile(filepath.Join(dir, "admin.token"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot read admin.token: %v\n", err)
		return 1
	}
	adminToken := strings.TrimSpace(string(adminBytes))
	tokenPath := resolvedTokenPath(configPath, config.TokenFile)
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	agentToken := strings.TrimSpace(string(tokenBytes))
	agentTokenID, err := gateway.LocalAgentTokenID(dir, agentToken)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	gatewayURL := config.Gateway
	api := &client.Client{Gateway: gatewayURL, Token: adminToken, Pin: config.GatewayPin}
	var created pairingCreateResponse
	createBody := map[string]any{
		"grant_token_id": agentTokenID,
		"ttl_seconds":    600,
	}
	if *replaceDevice != "" {
		createBody["replace_device"] = *replaceDevice
	}
	if err := api.Do("POST", "/v1/admin/pairings", createBody, &created); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	invite, err := client.EncodeInvite(client.Invite{
		Addrs: listen.Addrs, Pin: config.GatewayPin,
		PairingID: created.PairingID, Secret: created.Secret,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	printPairInstallHints(os.Stderr, version)
	if _, err := fmt.Fprintln(os.Stdout, invite); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}

	terminal := stdinIsTerminal()
	reader := bufio.NewReader(os.Stdin)
	expires := time.Unix(created.ExpiresAt, 0)
	for time.Now().Before(expires) {
		var listed pairingListResponse
		if err := api.Do("GET", "/v1/admin/pairings", nil, &listed); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		for _, pending := range listed.Pairings {
			if pending.PairingID != created.PairingID || pending.State != "pending" {
				continue
			}
			return confirmPairing(api, pending, agentTokenID, config, dir, terminal, reader)
		}
		time.Sleep(pairPollInterval)
	}
	fmt.Fprintln(os.Stderr, "pairing invitation expired before a device requested approval")
	return 1
}

func printPairInstallHints(w io.Writer, releaseVersion string) {
	if releaseVersion == "dev" {
		fmt.Fprintln(w, "dev 构建，请按 README 安装同一版本")
		return
	}
	releaseURL := fmt.Sprintf("https://github.com/zlxlabs/agent-remote-use/releases/download/v%s", releaseVersion)
	fmt.Fprintln(w, "macOS:")
	fmt.Fprintf(w, "curl -fsSL %s/install.sh | ARU_RELEASE_URL=%s sh\n", releaseURL, releaseURL)
	fmt.Fprintln(w, "Windows（PowerShell）:")
	fmt.Fprintf(w, "$env:ARU_RELEASE_URL='%s'; irm \"$env:ARU_RELEASE_URL/install.ps1\" | iex\n", releaseURL)
	fmt.Fprintln(w, "目标机执行 aru join 并粘贴下面的邀请串。")
}

func confirmPairing(api *client.Client, pending pairingInfo, agentTokenID string, config controlConfigFile, dataDir string, terminal bool, reader *bufio.Reader) int {
	replacing := pending.ReplaceDevice != ""
	resources := make([]string, 0, len(pending.OfferedResources))
	if !replacing {
		for _, resource := range pending.OfferedResources {
			if resource != "exec" && !strings.HasPrefix(resource, "exec:") && !slices.Contains(resources, resource) {
				resources = append(resources, resource)
			}
		}
	}
	fmt.Fprintf(os.Stdout, "配对请求：设备 %s；平台 %s；请求资源 %s；目标 Agent %s\n",
		pending.DeviceName, pending.Platform, strings.Join(pending.OfferedResources, ", "), agentTokenID)
	if replacing {
		fmt.Fprintln(os.Stdout, "替换只更换节点凭据，设备名与现有授权保持不变。")
	} else {
		fmt.Fprintln(os.Stdout, "授权后，该 Agent 可看屏幕、控制键鼠、使用该用户登录态。")
	}
	if !terminal {
		fmt.Fprintln(os.Stdout, manualApproveCommand(config, dataDir, pending.PairingID, resources, replacing))
		return 0
	}
	if !replacing && len(resources) == 0 {
		fmt.Fprintln(os.Stderr, "请求中没有可通过配对授权的资源（exec 不可经配对授权）")
		return 1
	}
	if replacing {
		fmt.Fprintf(os.Stdout, "批准替换设备 %s 的节点凭据并保留现有授权？[y/N]\n", pending.ReplaceDevice)
	} else {
		fmt.Fprintf(os.Stdout, "批准请求的非 exec 资源 %s？[y/N]\n", strings.Join(resources, ", "))
	}
	answer, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if strings.ToLower(strings.TrimSpace(answer)) != "y" {
		if err := api.Do("POST", "/v1/admin/pairings/reject", map[string]string{"pairing_id": pending.PairingID}, nil); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		rejected := proto.NewError(proto.PAIRING_REJECTED, "pairing rejected by local user")
		fmt.Fprintln(os.Stderr, rejected.Error())
		return 1
	}
	if err := api.Do("POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": pending.PairingID,
		"resources":  resources,
	}, nil); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	fmt.Fprintf(os.Stdout, "已批准设备 %s。\n", pending.DeviceName)
	var resourceCount int
	var deviceStatus string
	if replacing {
		resourceCount, deviceStatus, err = waitForReplacement(api, pending.PairingID, pending.DeviceName, time.Now, time.Sleep)
	} else {
		resourceCount, deviceStatus, err = waitForApprovedDevice(api, pending.DeviceName, time.Now, time.Sleep)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if resourceCount < 0 {
		fmt.Fprintf(os.Stdout, "节点已连接：%s（资源数未知）\n", pending.DeviceName)
	} else {
		fmt.Fprintf(os.Stdout, "节点已连接：%s（资源 %d 个）\n", pending.DeviceName, resourceCount)
	}
	if deviceStatus != proto.DeviceOnline {
		fmt.Fprintf(os.Stdout, "当前状态：%s；请在目标机执行 aru doctor 检查桌面就绪情况。\n", deviceStatus)
	}
	fmt.Fprintf(os.Stdout, "下一步：aru doctor --device %s --test\n", pending.DeviceName)
	return 0
}

func pairDeviceConnected(status string) bool {
	switch status {
	case proto.DeviceOnline, proto.DeviceLocked, proto.DevicePermissionMissing, proto.DeviceToolUnavailable:
		return true
	default:
		return false
	}
}

func waitForApprovedDevice(api *client.Client, deviceName string, now func() time.Time, sleep func(time.Duration)) (int, string, error) {
	deadline := now().Add(pairOnlineTimeout)
	lastStatus := ""
	for {
		if !now().Before(deadline) {
			return 0, "", pairDeviceNotOnlineError{deviceName: deviceName, status: lastStatus}
		}
		var status struct {
			Devices []struct {
				Name      string            `json:"name"`
				Status    string            `json:"status"`
				Resources []json.RawMessage `json:"resources"`
			} `json:"devices"`
		}
		if err := api.Do("GET", "/v1/status", nil, &status); err != nil {
			return 0, "", err
		}
		for _, device := range status.Devices {
			if device.Name == deviceName {
				lastStatus = device.Status
				if pairDeviceConnected(device.Status) && now().Before(deadline) {
					return len(device.Resources), device.Status, nil
				}
			}
		}
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return 0, "", pairDeviceNotOnlineError{deviceName: deviceName, status: lastStatus}
		}
		interval := pairPollInterval
		if remaining < interval {
			interval = remaining
		}
		sleep(interval)
	}
}

func waitForReplacement(api *client.Client, pairingID, deviceName string, now func() time.Time, sleep func(time.Duration)) (int, string, error) {
	deadline := now().Add(pairOnlineTimeout)
	lastStatus := ""
	consumed := false
	for now().Before(deadline) {
		var listed pairingListResponse
		if err := api.Do("GET", "/v1/admin/pairings", nil, &listed); err != nil {
			return 0, "", err
		}
		found := false
		for _, pairing := range listed.Pairings {
			if pairing.PairingID != pairingID {
				continue
			}
			found = true
			if pairing.CredentialCurrent == nil || pairing.DeviceStatus == nil {
				return 0, "", fmt.Errorf("pair-replace-version-mismatch: 网关不支持替换配对状态查询")
			}
			lastStatus = *pairing.DeviceStatus
			consumed = pairing.State == "consumed"
			if consumed && !*pairing.CredentialCurrent {
				return 0, "", fmt.Errorf("pair-replace-superseded: %s 的本次凭据已被取代", deviceName)
			}
			if consumed && pairDeviceConnected(*pairing.DeviceStatus) && now().Before(deadline) {
				var status struct {
					Devices []struct {
						Name      string            `json:"name"`
						Resources []json.RawMessage `json:"resources"`
					} `json:"devices"`
				}
				if api.Do("GET", "/v1/status", nil, &status) == nil {
					for _, device := range status.Devices {
						if device.Name == deviceName {
							return len(device.Resources), *pairing.DeviceStatus, nil
						}
					}
				}
				return -1, *pairing.DeviceStatus, nil
			}
		}
		if !found {
			return 0, "", fmt.Errorf("pair-replace-version-mismatch: 网关未返回本次配对状态")
		}
		remaining := deadline.Sub(now())
		if remaining > 0 {
			if remaining > pairPollInterval {
				remaining = pairPollInterval
			}
			sleep(remaining)
		}
	}
	if consumed {
		return 0, "", pairDeviceNotOnlineError{deviceName: deviceName, status: lastStatus}
	}
	message := fmt.Sprintf("pair-replace-not-switched: %s 的新凭据在 60 秒内未接管，旧节点凭据未被本次配对替换", deviceName)
	if lastStatus != "" {
		message += fmt.Sprintf("（最后状态：%s）", lastStatus)
	}
	return 0, "", errors.New(message)
}

type pairDeviceNotOnlineError struct {
	deviceName string
	status     string
}

func (e pairDeviceNotOnlineError) Error() string {
	message := fmt.Sprintf("pair-device-not-online: %s 批准成功，但 60 秒内节点未连上网关", e.deviceName)
	if e.status != "" {
		message += fmt.Sprintf("（最后状态：%s）", e.status)
	}
	return message + "\n请到目标机执行 aru doctor 查看节点服务与网关连通性"
}

func manualApproveCommand(config controlConfigFile, dataDir, pairingID string, resources []string, replacing bool) string {
	adminPath := filepath.Join(dataDir, "admin.token")
	command := fmt.Sprintf("ARU_GATEWAY=%s ARU_GATEWAY_PIN=%s ARU_TOKEN=\"$(< %s)\" aru admin pairing approve --pairing-id %s",
		shellQuote(config.Gateway), shellQuote(config.GatewayPin), shellQuote(adminPath), shellQuote(pairingID))
	if !replacing {
		command += " --resources " + shellQuote(strings.Join(resources, ","))
	}
	return command
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
