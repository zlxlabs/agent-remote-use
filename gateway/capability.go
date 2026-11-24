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

// 能力分级（设计）：ui 默认开；raw/exec/fs 要求令牌显式允许。
// 网关校验令牌（这里）；raw/exec 的设备侧配置在节点校验。

const capabilityUI = "ui"

// declaredCapabilities 是令牌可声明的非默认能力；ui 隐含存在、不可声明。
var declaredCapabilities = map[string]bool{
	"raw":  true,
	"exec": true,
	"fs":   true,
}

// capabilityPresetFull 是一键放权预设（#313）：面向个人/小团队充分接管
// 场景，展开为全部非默认能力。安全默认值不变：只有显式写 full 才展开。
const capabilityPresetFull = "full"

// fullPresetCapabilities 是 full 预设展开的能力清单（声明序）。
var fullPresetCapabilities = []string{"raw", "exec", "fs"}

// parseCapabilities 校验能力清单：逗号分隔、只认已声明值、去重；
// full 预设别名展开为全部非默认能力，可与单项混用（#313）。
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
		expanded := []string{c}
		if c == capabilityPresetFull {
			expanded = fullPresetCapabilities
		} else if !declaredCapabilities[c] {
			return nil, proto.NewError(proto.BAD_REQUEST, "unknown capability "+c)
		}
		for _, e := range expanded {
			if seen[e] {
				continue
			}
			seen[e] = true
			out = append(out, e)
		}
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

// callTimeoutFor 返回一次调用的服务端等待超时：exec/fs 动作默认 10 分钟
// （proto.ExecCallTimeout），其余用全局调用超时（默认 60 秒）。上限仍由
// ARU_CALL_TIMEOUT 的部署约束与节点进程超时分别把守。
func (g *Gateway) callTimeoutFor(device, resource, tool string) (time.Duration, error) {
	capability := g.capabilityOf(device, resource, tool)
	if capability == "exec" || capability == "fs" {
		return proto.ExecCallTimeout, nil
	}
	return g.callTimeout, nil
}

// auditSecretKey 返回审计 HMAC 密钥（Open 时加载或生成，见 gateway.go）。
func (g *Gateway) auditSecretKey() []byte { return g.auditKey }

// auditParams HMAC-masks every top-level param not listed in AuditPlainFields
// or FileFields. File refs stay plaintext so evidence can recover aru-file:<id>
// from stored params. exec secrets are still masked value-by-value; argv stays
// plaintext via the whitelist.
func (g *Gateway) auditParams(device, resource, tool string, params json.RawMessage) (string, error) {
	if len(params) == 0 || string(params) == "null" {
		return string(params), nil
	}
	maskSecrets := g.capabilityOf(device, resource, tool) == "exec"
	var plainFields []string
	if decl, ok := g.declarationFor(device, resource); ok {
		for _, action := range decl.Actions {
			if action.Name == tool {
				plainFields = append(plainFields, action.AuditPlainFields...)
				plainFields = append(plainFields, action.FileFields.Input...)
				plainFields = append(plainFields, action.FileFields.Output...)
				break
			}
		}
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(params, &m); err != nil || m == nil {
		return "", proto.NewError(proto.BAD_REQUEST, "audit params must be an object")
	}
	plain := make(map[string]bool, len(plainFields))
	for _, field := range plainFields {
		plain[field] = true
	}
	changed := false
	key := g.auditSecretKey()
	for field, raw := range m {
		if plain[field] {
			continue
		}
		if maskSecrets && field == "secrets" {
			continue
		}
		masked, err := hmacJSONField(key, raw)
		if err != nil {
			return "", err
		}
		m[field] = masked
		changed = true
	}
	if maskSecrets {
		rawSecrets, ok := m["secrets"]
		if ok && string(rawSecrets) != "null" {
			var secrets map[string]string
			if err := json.Unmarshal(rawSecrets, &secrets); err != nil {
				return "", proto.NewError(proto.BAD_REQUEST, "exec secrets must be a string map")
			}
			maskedSecrets := make(map[string]string, len(secrets))
			for name, value := range secrets {
				maskedSecrets[name] = auditHMAC(key, value)
			}
			b, err := json.Marshal(maskedSecrets)
			if err != nil {
				return "", err
			}
			m["secrets"] = b
			changed = true
		}
	}
	if !changed {
		return string(params), nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func hmacJSONField(key []byte, raw json.RawMessage) (json.RawMessage, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return json.Marshal(auditHMAC(key, text))
	}
	return json.Marshal(auditHMAC(key, string(raw)))
}

func auditHMAC(key []byte, value string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(value))
	return "hmac:" + hex.EncodeToString(mac.Sum(nil))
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
