package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// dialFakeNodeE2E 起一个进程内假节点：直连真实网关进程的 WS，按真实协议
// hello（声明 echo 资源），后续由测试控制设备状态上报。真实节点进程的锁屏
// 检测无法在测试里触发，锁屏/解锁只体现在网关收到的 device_status 帧上，
// 假节点回执形状（Op 回显回收 Reason、ReclaimID 原样）取自 node/reclaim_engine.go。
func dialFakeNodeE2E(t *testing.T, gwURL, nodeTok, device string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	header := http.Header{"Authorization": []string{"Bearer " + nodeTok}}
	conn, _, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(gwURL, "http://")+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device,
		BootID: "boot_e2e_locked", ResourceAdapters: map[string]string{"echo": "echo"},
		AdapterDigests:      map[string]string{"echo": proto.DeclDigest(echodecl.Declaration)},
		InflightDispatchIDs: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil || reply.Type != "hello_ok" {
		t.Fatalf("hello reply=%s decode=%v, want hello_ok", data, err)
	}
	return conn
}

func sendE2E(t *testing.T, conn *websocket.Conn, msg proto.WSMessage) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func readE2E(t *testing.T, conn *websocket.Conn, desc string) proto.WSMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, payload, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("%s: no frame from gateway: %v", desc, err)
	}
	var msg proto.WSMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatalf("%s: decode frame %s: %v", desc, payload, err)
	}
	return msg
}

// issue #80 端到端：真实网关二进制下，节点连接保持时设备上报 locked，整租约
// 归还立即成功并标待回收；上报 online（不重连）后网关在有界时间内下发回收，
// 收到成功回执后资源恢复，lease acquire 成功。
func TestE2ELockedReleaseResumesAfterUnlockWithoutReconnect(t *testing.T) {
	t.Parallel()
	gwURL, admin, agent, nodeTok := setupE2E(t, 0)
	conn := dialFakeNodeE2E(t, gwURL, nodeTok, "mac1")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--gateway", gwURL, "--token", agent)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
	grant := readE2E(t, conn, "acquire grant")
	if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" {
		t.Fatalf("frame=%+v want grant lease_update", grant)
	}

	// 锁屏上报（连接保持）→ 归还立即成功。
	sendE2E(t, conn, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "screen locked"})
	waitCLIStatus(t, gwURL, admin, "mac1", "locked")
	relRaw := runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agent)
	if !bytes.Contains(relRaw, []byte(`"reclaim_pending":true`)) {
		t.Fatalf("locked release want reclaim_pending, got %s", relRaw)
	}
	rel := readE2E(t, conn, "release lease_update")
	if rel.Type != proto.WSLeaseUpdate || rel.Op != "release" {
		t.Fatalf("frame=%+v want release lease_update", rel)
	}

	// 解锁恢复 online（ws 不断开）：网关下发回收帧。
	sendE2E(t, conn, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, Reason: "unlocked"})
	frame := readE2E(t, conn, "resume reclaim after online without reconnect")
	if frame.Type != proto.WSReclaim || frame.LeaseID != strings.SplitN(leaseOut.LeaseID, ".", 2)[0] ||
		frame.ReclaimID == "" || frame.Reason != "release_offline" {
		t.Fatalf("frame=%+v want reclaim lease_id=%s reason=release_offline with reclaim_id", frame, leaseOut.LeaseID)
	}

	// 节点完成回收序列，按真实回执形状回报。
	sendE2E(t, conn, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: frame.Reason, LeaseID: strings.SplitN(leaseOut.LeaseID, ".", 2)[0], Device: "mac1",
		Status: proto.ReclaimOK, ReclaimID: frame.ReclaimID,
		ResourceVerdicts: []proto.ResourceVerdict{{
			Resource: "echo", Clean: proto.CleanProven, Ready: true, Seq: 1, ActorPossible: false,
		}},
	})

	// 资源恢复可申请：拿到新租约。
	again := waitAvailableAgain(t, gwURL, agent, "mac1", "echo")
	if again == leaseOut.LeaseID {
		t.Fatalf("acquired stale lease %s", again)
	}
}
