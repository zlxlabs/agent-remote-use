package agentdevice

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// cleanupClaimRemains 核验完整的 live 与 stale 两个视图。遇到任一视图错误
// fail fast；有 claim 时返回第一个命中，错误文本仍保留旧判据字面量。
func (a *Adapter) cleanupClaimRemains(target Target, session string) (bool, string, error) {
	remains := false
	detail := ""
	for _, stale := range []bool{false, true} {
		sessions, err := a.claimSessions(target, stale)
		if err != nil {
			return false, "", err
		}
		if !remains && slicesContains(sessions, session) {
			remains = true
			detail = "device status (stale=" + strconv.FormatBool(stale) + ") still shows a claim owned by session " + session
		}
	}
	return remains, detail, nil
}

func cleanupClaimRemainsMessage(detail string) string {
	return "agentdevice-cleanup-claim-remains: " + detail
}

func cleanupClaimRemainsError(detail string) error {
	return proto.NewError(proto.TOOL_UNAVAILABLE, cleanupClaimRemainsMessage(detail))
}

// takeoverCleanupClaim 只使用 0.21.37 android-phone 录制的同 session 无 App
// open 与 plain close 序列。每步至多一次；任何失败都上抛给回收隔离。
func (a *Adapter) takeoverCleanupClaim(target Target, session, claimDetail string) error {
	claimRemains := cleanupClaimRemainsMessage(claimDetail)
	argv := []string{"open", "--timeout", androidOpenTimeout, "--session", session}
	argv = append(argv, target.deviceArgs()...)
	argv = append(argv, "--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir)
	out, err := a.run(a.cfg.Bin, argv)
	if err != nil {
		return fmt.Errorf("agentdevice-cleanup-takeover-failed: open: %s: %w", claimRemains, err)
	}
	if !successfulEnvelope(out) {
		return proto.NewError(proto.TOOL_UNAVAILABLE,
			fmt.Sprintf("agentdevice-cleanup-takeover-failed: open: %s: output is not a successful JSON envelope (stdout_bytes=%d)", claimRemains, len(out)))
	}

	argv = []string{"close", "--session", session}
	argv = append(argv, target.deviceArgs()...)
	argv = append(argv, "--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir)
	out, err = a.run(a.cfg.Bin, argv)
	if err != nil {
		return fmt.Errorf("agentdevice-cleanup-takeover-failed: second close: %s: %w", claimRemains, err)
	}
	if !successfulEnvelope(out) {
		return proto.NewError(proto.TOOL_UNAVAILABLE,
			fmt.Sprintf("agentdevice-cleanup-takeover-failed: second close: %s: output is not a successful JSON envelope (stdout_bytes=%d)", claimRemains, len(out)))
	}
	return nil
}

func successfulEnvelope(out []byte) bool {
	var envelope struct {
		Success *bool `json:"success"`
	}
	return json.Unmarshal(out, &envelope) == nil && envelope.Success != nil && *envelope.Success
}
