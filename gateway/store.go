package gateway

import (
	"database/sql"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type deviceRow struct {
	Name            string
	NodeTokenID     string
	ProtocolVersion string
	BootID          string
	Status          string
	Platform        string
	// Tags 以逗号分隔存储；标签值不含逗号与空白（写入时校验）。
	Tags      string
	LastSeen  sql.NullInt64
	CreatedAt int64
}

const deviceColumns = `name, node_token_id, protocol_version, boot_id, status, platform, tags, last_seen, created_at`

func (g *Gateway) insertDevice(name, tokenID string) error {
	_, err := g.db.Exec(
		`INSERT INTO devices(name, node_token_id, status, created_at) VALUES (?, ?, ?, ?)`,
		name, tokenID, proto.DeviceOffline, g.clock.Now().Unix(),
	)
	return err
}

// setDeviceMeta 写入平台与标签（admin device add）；标签逗号分隔存储。
func (g *Gateway) setDeviceMeta(name, platform string, tags []string) error {
	_, err := g.db.Exec(`UPDATE devices SET platform = ?, tags = ? WHERE name = ?`,
		platform, strings.Join(tags, ","), name)
	return err
}

func (g *Gateway) getDevice(name string) (*deviceRow, error) {
	row := g.db.QueryRow(`SELECT `+deviceColumns+` FROM devices WHERE name = ?`, name)
	var d deviceRow
	if err := row.Scan(&d.Name, &d.NodeTokenID, &d.ProtocolVersion, &d.BootID, &d.Status, &d.Platform, &d.Tags, &d.LastSeen, &d.CreatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, proto.NewError(proto.NO_MATCH, "device not found")
		}
		return nil, err
	}
	return &d, nil
}

// selectorCandidates 解析申请选择器：设备名精确匹配单台（查不到沿用
// getDevice 的 NO_MATCH）；否则按平台相等与标签全包含（AND）过滤，
// 返回名字排序的候选。无匹配返回空切片，由调用方转 NO_MATCH。
func (g *Gateway) selectorCandidates(name, platform string, tags []string) ([]deviceRow, error) {
	if name != "" {
		dev, err := g.getDevice(name)
		if err != nil {
			return nil, err
		}
		return []deviceRow{*dev}, nil
	}
	devs, err := g.listDevices()
	if err != nil {
		return nil, err
	}
	var out []deviceRow
	for _, d := range devs {
		if platform != "" && d.Platform != platform {
			continue
		}
		if !hasAllTags(d.Tags, tags) {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

// hasAllTags 报告设备标签（逗号分隔）是否包含全部给定标签。
func hasAllTags(deviceTags string, want []string) bool {
	for _, w := range want {
		matched := false
		for _, part := range strings.Split(deviceTags, ",") {
			if part == w {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (g *Gateway) setDeviceStatus(name, status, version, bootID string) error {
	_, err := g.db.Exec(
		`UPDATE devices SET status = ?, protocol_version = ?, boot_id = ?, last_seen = ? WHERE name = ?`,
		status, version, bootID, g.clock.Now().Unix(), name,
	)
	return err
}

func (g *Gateway) markOffline(name string) error {
	_, err := g.db.Exec(`UPDATE devices SET status = ?, last_seen = ? WHERE name = ?`, proto.DeviceOffline, g.clock.Now().Unix(), name)
	return err
}

func (g *Gateway) listDevices() ([]deviceRow, error) {
	rows, err := g.db.Query(`SELECT ` + deviceColumns + ` FROM devices ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deviceRow
	for rows.Next() {
		var d deviceRow
		if err := rows.Scan(&d.Name, &d.NodeTokenID, &d.ProtocolVersion, &d.BootID, &d.Status, &d.Platform, &d.Tags, &d.LastSeen, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

const leaseColumns = `id, device, holder_token_id, ttl_seconds, created_at, expires_at, released_at, reclaim_pending_at, reclaim_reason`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanLease(s rowScanner) (*lease.Lease, error) {
	var (
		id, device, holder, reclaimReason string
		ttl, created, expires             int64
		released, reclaimPending          sql.NullInt64
	)
	if err := s.Scan(&id, &device, &holder, &ttl, &created, &expires, &released, &reclaimPending, &reclaimReason); err != nil {
		return nil, err
	}
	l := &lease.Lease{
		ID:            id,
		Device:        device,
		HolderTokenID: holder,
		TTL:           time.Duration(ttl) * time.Second,
		CreatedAt:     time.Unix(created, 0).UTC(),
		ExpiresAt:     time.Unix(expires, 0).UTC(),
		ReclaimReason: reclaimReason,
	}
	if released.Valid {
		t := time.Unix(released.Int64, 0).UTC()
		l.ReleasedAt = &t
	}
	if reclaimPending.Valid {
		t := time.Unix(reclaimPending.Int64, 0).UTC()
		l.ReclaimPendingAt = &t
	}
	return l, nil
}

type leaseResourceRow struct {
	LeaseID    string
	Resource   string
	ReleasedAt sql.NullInt64
}

func scanLeaseResources(rows *sql.Rows) ([]leaseResourceRow, error) {
	defer rows.Close()
	var out []leaseResourceRow
	for rows.Next() {
		var r leaseResourceRow
		if err := rows.Scan(&r.LeaseID, &r.Resource, &r.ReleasedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func attachResources(leases []*lease.Lease, rows []leaseResourceRow) {
	byID := make(map[string]*lease.Lease, len(leases))
	for _, l := range leases {
		byID[l.ID] = l
	}
	for _, r := range rows {
		l := byID[r.LeaseID]
		if l == nil {
			continue
		}
		rh := lease.ResourceHeld{Name: r.Resource}
		if r.ReleasedAt.Valid {
			t := time.Unix(r.ReleasedAt.Int64, 0).UTC()
			rh.ReleasedAt = &t
		}
		l.Resources = append(l.Resources, rh)
	}
}

func (g *Gateway) queryLeases(where string, args ...any) ([]*lease.Lease, error) {
	rows, err := g.db.Query(`SELECT `+leaseColumns+` FROM leases `+where, args...)
	if err != nil {
		return nil, err
	}
	var out []*lease.Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	resRows, err := g.db.Query(`SELECT lease_id, resource, released_at FROM lease_resources ORDER BY lease_id, resource`)
	if err != nil {
		return nil, err
	}
	resList, err := scanLeaseResources(resRows)
	if err != nil {
		return nil, err
	}
	attachResources(out, resList)
	return out, nil
}

// loadActiveLeases 返回进行中的租约（未归还且未待回收），供节点重连推送。
func (g *Gateway) loadActiveLeases() ([]*lease.Lease, error) {
	return g.queryLeases(`WHERE released_at IS NULL AND reclaim_pending_at IS NULL ORDER BY created_at, id`)
}

// loadRecoverableLeases 返回恢复扫描的对象：未归还的全部租约，
// 由 lease.Recover 自行排除待回收租约。
func (g *Gateway) loadRecoverableLeases() ([]*lease.Lease, error) {
	return g.queryLeases(`WHERE released_at IS NULL ORDER BY created_at, id`)
}

func (g *Gateway) getLease(id string) (*lease.Lease, error) {
	leases, err := g.queryLeases(`WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(leases) == 0 {
		return nil, proto.NewError(proto.NOT_FOUND, "lease not found")
	}
	return leases[0], nil
}

// loadHoldings 汇总互斥判定用的占用：未归还或待回收租约的未归还资源。
// 待回收租约保留占用是设计要求：清理完成前互斥继续有效。
func (g *Gateway) loadHoldings() ([]lease.Holding, error) {
	rows, err := g.db.Query(`SELECT l.id, l.holder_token_id, l.device, r.resource
		FROM leases l JOIN lease_resources r ON r.lease_id = l.id
		WHERE (l.released_at IS NULL OR l.reclaim_pending_at IS NOT NULL) AND r.released_at IS NULL
		ORDER BY l.created_at, l.id, r.resource`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []lease.Holding
	var cur *lease.Holding
	for rows.Next() {
		var id, holder, device, resource string
		if err := rows.Scan(&id, &holder, &device, &resource); err != nil {
			return nil, err
		}
		if cur == nil || cur.LeaseID != id {
			out = append(out, lease.Holding{LeaseID: id, Holder: holder, Device: device})
			cur = &out[len(out)-1]
		}
		cur.Resources = append(cur.Resources, resource)
	}
	return out, rows.Err()
}

func (g *Gateway) loadResourceStates() ([]lease.ResourceState, error) {
	rows, err := g.db.Query(`SELECT device, resource, state FROM resource_states ORDER BY device, resource`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []lease.ResourceState
	for rows.Next() {
		var s lease.ResourceState
		if err := rows.Scan(&s.Device, &s.Resource, &s.State); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// setResourceState 落一行资源状态（draining/quarantined）；恢复可用用
// clearResourceState 删行表达（无行即可授）。
func (g *Gateway) setResourceState(device, resource, state string) error {
	_, err := g.db.Exec(
		`INSERT INTO resource_states(device, resource, state, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(device, resource) DO UPDATE SET state = excluded.state, updated_at = excluded.updated_at`,
		device, resource, state, g.clock.Now().Unix(),
	)
	return err
}

func (g *Gateway) clearResourceState(device, resource string) error {
	_, err := g.db.Exec(`DELETE FROM resource_states WHERE device = ? AND resource = ?`, device, resource)
	return err
}

// insertLease 落库一条新租约与它的全部资源；lease_resources 上的活跃唯一索引
// 是互斥的第二道防线（第一道是 g.mu 串行化后的 CheckAcquire）。
func (g *Gateway) insertLease(l *lease.Lease) error {
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		l.ID, l.Device, l.HolderTokenID, int64(l.TTL/time.Second), l.CreatedAt.Unix(), l.ExpiresAt.Unix(),
	); err != nil {
		return err
	}
	for _, r := range l.Resources {
		if _, err := tx.Exec(
			`INSERT INTO lease_resources(lease_id, device, resource, released_at) VALUES (?, ?, ?, NULL)`,
			l.ID, l.Device, r.Name,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (g *Gateway) updateLeaseTimes(l *lease.Lease) error {
	_, err := g.db.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`,
		l.ExpiresAt.Unix(), l.ID)
	return err
}

// hasActiveLease 报告令牌名下是否有进行中的租约（防死锁判定用）。
func (g *Gateway) hasActiveLease(tokenID string) (bool, error) {
	var n int
	err := g.db.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM leases WHERE holder_token_id = ? AND released_at IS NULL AND reclaim_pending_at IS NULL)`,
		tokenID,
	).Scan(&n)
	return n > 0, err
}

// extendLease 一个事务内更新租约时间并追加资源，保持全拿或全不拿。
func (g *Gateway) extendLease(l *lease.Lease, adds []string) error {
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE leases SET expires_at = ? WHERE id = ?`,
		l.ExpiresAt.Unix(), l.ID); err != nil {
		return err
	}
	for _, a := range adds {
		if _, err := tx.Exec(
			`INSERT INTO lease_resources(lease_id, device, resource, released_at) VALUES (?, ?, ?, NULL)`,
			l.ID, l.Device, a,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (g *Gateway) updateReclaim(l *lease.Lease) error {
	var pending any
	if l.ReclaimPendingAt != nil {
		pending = l.ReclaimPendingAt.Unix()
	}
	_, err := g.db.Exec(`UPDATE leases SET reclaim_pending_at = ?, reclaim_reason = ? WHERE id = ?`,
		pending, l.ReclaimReason, l.ID)
	return err
}

// clearReclaimPending 清除租约的待回收标记（回收已到终态）。
func (g *Gateway) clearReclaimPending(leaseID string) error {
	_, err := g.db.Exec(`UPDATE leases SET reclaim_pending_at = NULL, reclaim_reason = '' WHERE id = ?`, leaseID)
	return err
}

// saveReleased 全量归还：租约行与全部资源行同时打上归还时间。
func (g *Gateway) saveReleased(l *lease.Lease) error {
	if l.ReleasedAt == nil {
		return proto.NewError(proto.INTERNAL, "released_at missing")
	}
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, l.ReleasedAt.Unix(), l.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ? AND released_at IS NULL`, l.ReleasedAt.Unix(), l.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// saveResourceReleased 部分归还：只释放一个资源。
func (g *Gateway) saveResourceReleased(leaseID, resource string, at time.Time) error {
	res, err := g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ? AND resource = ? AND released_at IS NULL`,
		at.Unix(), leaseID, resource)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return proto.NewError(proto.NOT_FOUND, "resource not held by lease")
	}
	return nil
}

// sweepExpired 把过期的进行中租约标记为待回收，返回被标记的租约。
func (g *Gateway) sweepExpired(now time.Time) ([]*lease.Lease, error) {
	leases, err := g.queryLeases(`WHERE released_at IS NULL AND reclaim_pending_at IS NULL AND expires_at < ?`, now.Unix())
	if err != nil {
		return nil, err
	}
	var marked []*lease.Lease
	for _, l := range leases {
		m, changed := lease.MarkExpired(now, l)
		if !changed {
			continue
		}
		if err := g.updateReclaim(m); err != nil {
			return nil, err
		}
		marked = append(marked, m)
	}
	return marked, nil
}

func (g *Gateway) lastAlive() (time.Time, bool) {
	var v int64
	err := g.db.QueryRow(`SELECT value FROM gateway_state WHERE key = 'last_alive'`).Scan(&v)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(v, 0).UTC(), true
}

func (g *Gateway) writeAlive(now time.Time) error {
	_, err := g.db.Exec(`INSERT INTO gateway_state(key, value) VALUES ('last_alive', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, now.Unix())
	return err
}

type callRow struct {
	TokenID    string
	CallID     string
	DispatchID string
	ParamsHash string
	LeaseID    string
	Device     string
	Resource   string
	Tool       string
	Params     string
	Status     string
	Result     sql.NullString
	Err        sql.NullString
}

func (g *Gateway) insertCall(c callRow) error {
	_, err := g.db.Exec(
		`INSERT INTO calls(token_id, call_id, dispatch_id, params_hash, lease_id, device, resource, tool, params, status, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.TokenID, c.CallID, c.DispatchID, c.ParamsHash, c.LeaseID, c.Device, c.Resource, c.Tool, c.Params, c.Status, g.clock.Now().Unix(),
	)
	return err
}

func (g *Gateway) getCall(tokenID, callID string) (*callRow, error) {
	row := g.db.QueryRow(
		`SELECT token_id, call_id, dispatch_id, params_hash, lease_id, device, resource, tool, params, status, result, error FROM calls WHERE token_id = ? AND call_id = ?`,
		tokenID, callID,
	)
	var c callRow
	if err := row.Scan(&c.TokenID, &c.CallID, &c.DispatchID, &c.ParamsHash, &c.LeaseID, &c.Device, &c.Resource, &c.Tool, &c.Params, &c.Status, &c.Result, &c.Err); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &c, nil
}

func (g *Gateway) updateCall(tokenID, callID, status, result, errText string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, err := g.db.Exec(
		`UPDATE calls SET status = ?, result = ?, error = ? WHERE token_id = ? AND call_id = ?`,
		status, nullIfEmpty(result), nullIfEmpty(errText), tokenID, callID,
	)
	return err
}

// updateCallByDispatch 按 dispatch_id 把仍是 RESULT_UNKNOWN 的调用更新为真实结果
// 或 LOST。返回是否更新；无行或已终态时不覆盖。用于节点断连重连后上报的结果：
// RESULT_UNKNOWN 不是终态，节点上报后变成真实结果。
func (g *Gateway) updateCallByDispatch(dispatchID, status, result, errText string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	res, err := g.db.Exec(
		`UPDATE calls SET status = ?, result = ?, error = ? WHERE dispatch_id = ? AND status = ?`,
		status, nullIfEmpty(result), nullIfEmpty(errText), dispatchID, proto.CallUnknown,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// markUnknownLost 把一台设备上全部 RESULT_UNKNOWN 的调用定为终态 LOST
// （节点重启时缓存丢失，结果无法恢复）。
func (g *Gateway) markUnknownLost(device string) error {
	_, err := g.db.Exec(
		`UPDATE calls SET status = ?, error = ? WHERE device = ? AND status = ?`,
		proto.LOST, proto.LOST, device, proto.CallUnknown,
	)
	return err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
