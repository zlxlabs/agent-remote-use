package proto

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
)

const (
	ProtocolVersion = "1"
	MaxWSMessage    = 16 << 20

	DeviceOnline          = "online"
	DeviceOffline         = "offline"
	DeviceVersionMismatch = "version_mismatch"

	CallRunning   = "RUNNING"
	CallSucceeded = "SUCCEEDED"
	CallFailed    = "FAILED"
	CallUnknown   = RESULT_UNKNOWN

	KindAdmin = "admin"
	KindAgent = "agent"
	KindNode  = "node"
)

type AdapterDecl struct {
	Name     string
	Resource string
	Actions  []ActionDecl
}

type ActionDecl struct {
	Name       string
	Capability string
	// FileFields 声明该动作的文件输入/输出字段，定义见 proto/file.go；
	// 零值表示动作不涉及文件通道。
	FileFields FileFieldDecl
}

type LeaseWire struct {
	ID     string `json:"id"`
	Device string `json:"device"`
	// Resources 是多资源租约的资源列表；Resource 是单资源时期的旧字段，
	// 节点在 Resources 为空时回退读它（兼容旧推送）。
	Resources        []string `json:"resources,omitempty"`
	Resource         string   `json:"resource,omitempty"`
	Holder           string   `json:"holder,omitempty"`
	RemainingSeconds int64    `json:"remaining_seconds,omitempty"`
}

type WSMessage struct {
	Type            string          `json:"type"`
	ProtocolVersion string          `json:"protocol_version,omitempty"`
	Device          string          `json:"device,omitempty"`
	BootID          string          `json:"boot_id,omitempty"`
	Adapters        []string        `json:"adapters,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	GatewayVersion  string          `json:"gateway_version,omitempty"`
	NodeVersion     string          `json:"node_version,omitempty"`
	CallID          string          `json:"call_id,omitempty"`
	DispatchID      string          `json:"dispatch_id,omitempty"`
	LeaseID         string          `json:"lease_id,omitempty"`
	Resource        string          `json:"resource,omitempty"`
	Tool            string          `json:"tool,omitempty"`
	Params          json.RawMessage `json:"params,omitempty"`
	Status          string          `json:"status,omitempty"`
	Result          json.RawMessage `json:"result,omitempty"`
	Error           string          `json:"error,omitempty"`
	Lease           *LeaseWire      `json:"lease,omitempty"`
	Op              string          `json:"op,omitempty"`
}

func NewID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func Log(callID, leaseID, device, msg string) {
	if callID == "" {
		callID = "-"
	}
	if leaseID == "" {
		leaseID = "-"
	}
	if device == "" {
		device = "-"
	}
	log.Printf("call_id=%s lease_id=%s device=%s %s", callID, leaseID, device, msg)
}
