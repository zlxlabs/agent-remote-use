package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// 能力分级（设计）：ui 默认开；raw/exec 要求设备配置和令牌都允许。
// 网关校验令牌（这里），节点校验设备配置（node/stage_authorize.go）。

const capabilityUI = "ui"

// declaredCapabilities 是令牌可声明的非默认能力；ui 隐含存在、不可声明。
var declaredCapabilities = map[string]bool{
	"raw":  true,
	"exec": true,
}

// parseCapabilities 校验能力清单：逗号分隔、只认已声明值、去重。
// 空串是合法值（只有隐含的 ui）。未知值拒绝不静默忽略。
func parseCapabilities(v string) ([]string, error) {
	if strings.TrimSpace(v) != v {
		return nil, proto.NewError(proto.BAD_REQUEST, "capabilities must not have surrounding whitespace")
	}
	var out []string
	seen := make(map[string]bool)
	for _, c := range strings.Split(v, ",") {
		if c == "" {
			continue
		}
		if !declaredCapabilities[c] {
			return nil, proto.NewError(proto.BAD_REQUEST, "unknown capability "+c)
		}
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out, nil
}

func capabilitiesString(caps []string) string { return strings.Join(caps, ",") }

// tokenAllowsCapability 报告令牌是否允许能力：ui 恒允许（默认开），
// 其余能力要求令牌显式声明。
func tokenAllowsCapability(caps string, capability string) bool {
	if capability == capabilityUI || capability == "" {
		return true
	}
	for _, c := range strings.Split(caps, ",") {
		if c == capability {
			return true
		}
	}
	return false
}

// checkCapability 是调用下发前的能力闸（反例 5）：动作声明的能力未被令牌
// 允许时拒绝，错误码 CAPABILITY_DENIED。
func (g *Gateway) checkCapability(id *identity, device, resource, tool string) error {
	capability := g.capabilityOf(device, resource, tool)
	if tokenAllowsCapability(id.capabilities, capability) {
		return nil
	}
	return proto.NewError(proto.CAPABILITY_DENIED, "token does not allow capability "+capability)
}

// capabilityOf 取设备+资源+动作声明的能力；未声明时返回默认 ui，调用入口
// 仍由 knownAction 默认拒绝未声明动作。
func (g *Gateway) capabilityOf(device, resource, tool string) string {
	decl, ok := g.declarationFor(device, resource)
	if !ok {
		return capabilityUI
	}
	for _, action := range decl.Actions {
		if action.Name == tool {
			if action.Capability == "" {
				return capabilityUI
			}
			return action.Capability
		}
	}
	return capabilityUI
}

// callTimeoutFor 返回一次调用的服务端等待超时：exec 类动作默认 10 分钟
// （proto.ExecCallTimeout），其余用全局调用超时（默认 60 秒）。上限仍由
// ARU_CALL_TIMEOUT 的部署约束与节点进程超时分别把守。
func (g *Gateway) callTimeoutFor(device, resource, tool string) (time.Duration, error) {
	if g.capabilityOf(device, resource, tool) == "exec" {
		return proto.ExecCallTimeout, nil
	}
	return g.callTimeout, nil
}

// auditSecretKey 返回审计 HMAC 密钥（Open 时加载或生成，见 gateway.go）。
func (g *Gateway) auditSecretKey() []byte { return g.auditKey }

// auditParams 返回落库/审计用的参数：exec 动作的 secrets 真值替换成网关
// 密钥的 HMAC（设计「--secret-arg 只记 HMAC」）；argv 明文保留；其他适配器
// 维持现状原样存储。params 本身（下发 WS 用）不被改动。
func (g *Gateway) auditParams(device, resource, tool string, params json.RawMessage) (string, error) {
	if g.capabilityOf(device, resource, tool) != "exec" || len(params) == 0 || string(params) == "null" {
		return string(params), nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(params, &m); err != nil || m == nil {
		if tool == "run_script" {
			return "", proto.NewError(proto.BAD_REQUEST, "ego audit params must be an object")
		}
		return string(params), nil
	}
	if tool == "run_script" {
		var script string
		if raw, ok := m["script"]; !ok || json.Unmarshal(raw, &script) != nil {
			return "", proto.NewError(proto.BAD_REQUEST, "ego audit script must be a string")
		}
		mac := hmac.New(sha256.New, g.auditSecretKey())
		mac.Write([]byte(script))
		maskedScript, err := json.Marshal("hmac:" + hex.EncodeToString(mac.Sum(nil)))
		if err != nil {
			return "", err
		}
		m["script"] = maskedScript
	}
	raw, ok := m["secrets"]
	if !ok || string(raw) == "null" {
		if tool != "run_script" {
			return string(params), nil
		}
		nb, err := json.Marshal(m)
		return string(nb), err
	}
	var secrets map[string]string
	if err := json.Unmarshal(raw, &secrets); err != nil {
		if tool == "run_script" {
			return "", proto.NewError(proto.BAD_REQUEST, "ego audit secrets must be an object")
		}
		return string(params), nil
	}
	masked := make(map[string]string, len(secrets))
	for k, v := range secrets {
		mac := hmac.New(sha256.New, g.auditSecretKey())
		mac.Write([]byte(v))
		masked[k] = "hmac:" + hex.EncodeToString(mac.Sum(nil))
	}
	b, err := json.Marshal(masked)
	if err != nil {
		return string(params), err
	}
	m["secrets"] = b
	nb, err := json.Marshal(m)
	if err != nil {
		return string(params), err
	}
	return string(nb), nil
}

// ensureAuditKey 从 gateway_state 读审计密钥，首次调用生成并落库。
func (g *Gateway) ensureAuditKey() error {
	var v string
	err := g.db.QueryRow(`SELECT value FROM gateway_state WHERE key = 'audit_key'`).Scan(&v)
	if err == nil {
		key, decErr := hex.DecodeString(v)
		if decErr != nil || len(key) != 32 {
			return proto.NewError(proto.INTERNAL, "audit_key corrupt")
		}
		g.auditKey = key
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	enc := hex.EncodeToString(key)
	if _, err := g.db.Exec(`INSERT INTO gateway_state(key, value) VALUES ('audit_key', ?)`, enc); err != nil {
		return err
	}
	g.auditKey = key
	return nil
}
