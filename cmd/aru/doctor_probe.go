package main

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	doctorResourceEcho     = "echo"
	doctorEchoProbeMessage = "aru-doctor"
)

func doctorAcquireLease(gateway, pin, token, device, resource string) (string, error) {
	// #494 客户端前置生成句柄：请求体带 lease_id 与 secret 哈希，网关
	// 响应不再含 lease 字段，句柄来自本地生成值。
	leaseID, secret, err := proto.NewLeaseHandle()
	if err != nil {
		return "", err
	}
	handle := leaseID + "." + secret
	body := map[string]any{
		"device": device, "resources": []string{resource}, "holder": "aru-doctor",
		"lease_id": leaseID, "holder_key_hash": proto.HashLeaseSecret(secret),
	}
	if err := doctorClient(gateway, pin, token).Do(http.MethodPost, "/v1/leases", body, nil); err != nil {
		return "", err
	}
	return handle, nil
}

func doctorCallListWindows(gateway, pin, token, leaseHandle string) (json.RawMessage, error) {
	callID, err := proto.NewID("c_")
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"call_id": callID, "lease_id": leaseHandle, "resource": lease.ResourceDesktop,
		"tool": "list-windows", "params": map[string]any{},
	}
	var out json.RawMessage
	err = doctorClient(gateway, pin, token).Do(http.MethodPost, "/v1/calls", body, &out)
	return out, err
}

func doctorCallEcho(gateway, pin, token, leaseHandle string) (json.RawMessage, error) {
	callID, err := proto.NewID("c_")
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"call_id": callID, "lease_id": leaseHandle, "resource": doctorResourceEcho,
		"tool": "echo", "params": map[string]any{"message": doctorEchoProbeMessage},
	}
	var out json.RawMessage
	err = doctorClient(gateway, pin, token).Do(http.MethodPost, "/v1/calls", body, &out)
	return out, err
}

func doctorReleaseLease(gateway, pin, token, leaseHandle string) error {
	body := map[string]any{"lease_id": leaseHandle}
	var out json.RawMessage
	return doctorClient(gateway, pin, token).Do(http.MethodPost, "/v1/leases/release", body, &out)
}

// selectDoctorTestResource 根据 /v1/status 返回的目标设备资源决定 --test
// 探测的资源：优先 desktop:agent-desktop；若设备无桌面能力但有 echo（例如
// 无头 Linux 节点）则改测 echo；设备不在列表中或两者皆无时保持默认 desktop，
// 交由后续申请返回明确协议错误。
func selectDoctorTestResource(devices []doctorDevice, device string) string {
	for _, d := range devices {
		if d.Name != device {
			continue
		}
		hasEcho := false
		for _, r := range d.Resources {
			name, _ := r["resource"].(string)
			if name == lease.ResourceDesktop {
				return lease.ResourceDesktop
			}
			if name == doctorResourceEcho {
				hasEcho = true
			}
		}
		if hasEcho {
			return doctorResourceEcho
		}
		return lease.ResourceDesktop
	}
	return lease.ResourceDesktop
}

// runDoctorTest 走一次首次闭环：按目标设备可用资源申请 desktop:agent-desktop
// 或 echo 租约 → 调用对应只读探针（list-windows 或 echo）→ 归还。申请成功后的
// 任何失败路径都必须归还租约；不重试、不重发。
func runDoctorTest(deps doctorDeps, cfg *controlConfigFile, controlPath, device string, devices []doctorDevice) *doctorTestResult {
	resource := selectDoctorTestResource(devices, device)
	res := &doctorTestResult{Device: device, Resource: resource, Stage: "acquire"}
	token, err := readDoctorToken(resolvedTokenPath(controlPath, cfg.TokenFile))
	if err != nil {
		res.Detail = "Agent 令牌文件读取失败：" + err.Error()
		return res
	}
	gw, pin := cfg.Gateway, cfg.GatewayPin
	leaseID, err := deps.hooks.acquire(gw, pin, token, device, resource)
	if err != nil {
		res.Detail = doctorDescribeErr(err)
		res.Next = doctorTestNext(err, device)
		return res
	}
	res.LeaseID = leaseID
	var callErr error
	if resource == doctorResourceEcho {
		var result json.RawMessage
		result, callErr = deps.hooks.callEcho(gw, pin, token, leaseID)
		if callErr == nil {
			callErr = doctorVerifyEcho(result)
		}
	} else {
		var result json.RawMessage
		result, callErr = deps.hooks.callWindows(gw, pin, token, leaseID)
		if callErr == nil {
			var count int
			count, callErr = doctorWindowCount(result)
			if callErr == nil {
				res.Windows = &count
			}
		}
	}
	if callErr != nil {
		res.Stage = "call"
		res.Detail = doctorDescribeErr(callErr)
		res.Next = doctorTestNext(callErr, device)
		if relErr := deps.hooks.release(gw, pin, token, leaseID); relErr != nil {
			res.Stage = "release"
			res.Detail += "；归还租约失败：" + relErr.Error()
			res.Next = "aru lease release --lease " + leaseID
		} else {
			res.Detail += "；租约已归还"
		}
		return res
	}
	if err := deps.hooks.release(gw, pin, token, leaseID); err != nil {
		res.Stage = "release"
		res.Detail = "归还租约失败：" + err.Error()
		res.Next = "aru lease release --lease " + leaseID
		return res
	}
	res.Stage = "done"
	res.OK = true
	if resource == doctorResourceEcho {
		res.Detail = "echo 调用正常；租约已归还"
	} else {
		res.Detail = fmt.Sprintf("list-windows 返回 %d 个窗口；租约已归还", *res.Windows)
	}
	return res
}

// doctorWindowCount 从调用响应取窗口数量：只认 SUCCEEDED，工具输出须为
// 上游 list-windows 形状（顶层带 data 数组，与 adapter/desktop 的录制一致），
// 不读任何标题。
func doctorWindowCount(result json.RawMessage) (int, error) {
	var body struct {
		Status string          `json:"status"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(result, &body); err != nil {
		return 0, fmt.Errorf("调用结果不是 JSON：%w", err)
	}
	if body.Status != proto.CallSucceeded {
		if body.Error != "" {
			return 0, fmt.Errorf("list-windows 失败（%s）", body.Error)
		}
		return 0, fmt.Errorf("list-windows 状态 %s，无结果", body.Status)
	}
	var tool struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body.Result, &tool); err != nil {
		return 0, fmt.Errorf("list-windows 输出不是预期的 JSON 对象：%w", err)
	}
	return len(tool.Data), nil
}

// doctorVerifyEcho 校验 echo 探针响应：只认 SUCCEEDED 且回显的 message 与发出一致。
func doctorVerifyEcho(result json.RawMessage) error {
	var body struct {
		Status string          `json:"status"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(result, &body); err != nil {
		return fmt.Errorf("调用结果不是 JSON：%w", err)
	}
	if body.Status != proto.CallSucceeded {
		if body.Error != "" {
			return fmt.Errorf("echo 失败（%s）", body.Error)
		}
		return fmt.Errorf("echo 状态 %s，无结果", body.Status)
	}
	var tool struct {
		Tool   string `json:"tool"`
		Params struct {
			Message string `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body.Result, &tool); err != nil {
		return fmt.Errorf("echo 输出不是预期的 JSON 对象：%w", err)
	}
	if tool.Tool != "echo" || tool.Params.Message != doctorEchoProbeMessage {
		return fmt.Errorf("echo 回显不匹配：tool=%q message=%q", tool.Tool, tool.Params.Message)
	}
	return nil
}
