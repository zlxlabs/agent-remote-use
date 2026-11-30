package gateway

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerRoutes(
		route{method: http.MethodPost, path: "/v1/node/leave", kinds: require(proto.KindNode), fn: handleNodeLeave},
		route{method: http.MethodPost, path: "/v1/admin/devices/remove", kinds: adminOnly, fn: handleAdminDeviceRemove},
	)
}

func handleNodeLeave(g *Gateway, id *identity, w http.ResponseWriter, _ *http.Request) {
	if err := g.removeDevice(id.device, id.tokenID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"removed": id.device})
}

func handleAdminDeviceRemove(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "name required"))
		return
	}
	if err := g.removeDevice(req.Name, ""); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"removed": req.Name})
}

// removeDevice 是节点自助 leave 与管理员补偿 remove 共用的事务边界：存在
// 有效或待回收租约时不改任何数据；成功时撤销节点令牌、删除全部 Agent
// grant 与设备状态，作废本次登记的配对批准，并删除设备行。审计表只保存 device 文本且无设备外键，
// 因此删除设备行不会破坏既有调用/租约审计；删除 resource_states 防止同名
// 设备重新加入时继承旧设备状态。
func (g *Gateway) removeDevice(name, expectedNodeTokenID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var tokenID string
	if err := tx.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, name).Scan(&tokenID); err != nil {
		if err == sql.ErrNoRows {
			return proto.NewError(proto.NO_MATCH, "device not found")
		}
		return err
	}
	if expectedNodeTokenID != "" && expectedNodeTokenID != tokenID {
		return proto.NewError(proto.UNAUTHORIZED, "node token is no longer current for this device")
	}
	if expectedNodeTokenID != "" {
		var revoked sql.NullInt64
		if err := tx.QueryRow(`SELECT revoked_at FROM tokens WHERE id = ?`, expectedNodeTokenID).Scan(&revoked); err != nil {
			return err
		}
		if revoked.Valid {
			return proto.NewError(proto.UNAUTHORIZED, "revoked token")
		}
	}

	now := g.clock.Now().Unix()
	var holder string
	err = tx.QueryRow(`SELECT COALESCE(holder_label, '') FROM leases
		WHERE device = ? AND ((released_at IS NULL AND expires_at >= ?) OR reclaim_pending_at IS NOT NULL)
		ORDER BY created_at, id LIMIT 1`, name, now).Scan(&holder)
	if err == nil {
		if holder == "" {
			holder = "unknown"
		}
		return proto.NewError(proto.CONFLICT, fmt.Sprintf("device has an active or pending lease held by %s", holder))
	}
	if err != sql.ErrNoRows {
		return err
	}

	// 已自然过期、尚未被后台清扫的租约不再阻止退出；同事务释放资源行，
	// 避免它们的活动唯一索引妨碍同名设备重新加入后的租约申请。
	if _, err := tx.Exec(`UPDATE leases SET released_at = ? WHERE device = ? AND released_at IS NULL AND expires_at < ?`, now, name, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE lease_resources SET released_at = ? WHERE device = ? AND released_at IS NULL AND lease_id IN (
		SELECT id FROM leases WHERE device = ? AND released_at = ?
	)`, now, name, name, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, now, tokenID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM token_resources WHERE device = ?`, name); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM resource_states WHERE device = ?`, name); err != nil {
		return err
	}
	// 配对批准不能跟着设备名跨越删除与重建。与删除一起提交，避免 collect
	// 在看到已重建的设备时仍能使用旧批准；清除会话散列使旧请求无法再改失败计数。
	if _, err := tx.Exec(`UPDATE pairings SET state = ?, session_key_hash = NULL WHERE device = ? AND state = ?`,
		pairingRejected, name, pairingApproved); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM devices WHERE name = ?`, name); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	// 数据库提交后关闭既有 WebSocket。节点令牌已被撤销，任何重连都会在
	// authenticate 阶段失败。持锁读取会话，close 不会等待会话 goroutine。
	s := g.conns[name]
	if s != nil && s.tokenID == tokenID {
		proto.Log("-", "-", name, "device_removed_disconnect")
		s.close("device removed")
	}
	delete(g.resourceAdapters, name)
	delete(g.reclaimInFlight, name)
	delete(g.desktopOnly, name)
	delete(g.leaseSeqs, name)
	g.readiness.mu.Lock()
	delete(g.readiness.boot, name)
	for key := range g.readiness.seq {
		if strings.HasPrefix(key, name+"\x1f") {
			delete(g.readiness.seq, key)
		}
	}
	g.readiness.mu.Unlock()
	return nil
}
