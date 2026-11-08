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

// insertRegisteredDevice 在同一事务里写入节点令牌、设备行和平台/标签。
// 同名设备已存在时不插入令牌，避免孤儿行。
func (g *Gateway) insertRegisteredDevice(name string, rec tokenRow, platform string, tags []string) error {
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing string
	err = tx.QueryRow(`SELECT name FROM devices WHERE name = ?`, name).Scan(&existing)
	if err == nil {
		return proto.NewError(proto.BAD_REQUEST, "device already exists")
	}
	if err != sql.ErrNoRows {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO tokens(id, kind, hash, user_id, device, capabilities, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.id, rec.kind, rec.hash, rec.user, rec.device, capabilitiesString(rec.capabilities), g.clock.Now().Unix(),
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO devices(name, node_token_id, status, created_at) VALUES (?, ?, ?, ?)`,
		name, rec.id, proto.DeviceOffline, g.clock.Now().Unix(),
	); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE devices SET platform = ?, tags = ? WHERE name = ?`,
		platform, strings.Join(tags, ","), name); err != nil {
		return err
	}
	return tx.Commit()
}

// rotateDeviceNodeToken 为已有设备换发节点令牌：设备名不变，旧令牌吊销。
// 设备不存在时返回 NOT_FOUND，且不插入令牌。
func (g *Gateway) rotateDeviceNodeToken(name string) (plain string, rec tokenRow, oldID string, err error) {
	tx, err := g.db.Begin()
	if err != nil {
		return "", tokenRow{}, "", err
	}
	defer tx.Rollback()
	if err := tx.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, name).Scan(&oldID); err != nil {
		if err == sql.ErrNoRows {
			return "", tokenRow{}, "", proto.NewError(proto.NOT_FOUND, "device not found")
		}
		return "", tokenRow{}, "", err
	}
	plain, rec, err = newToken(proto.KindNode, "", name)
	if err != nil {
		return "", tokenRow{}, "", err
	}
	if _, err := tx.Exec(
		`INSERT INTO tokens(id, kind, hash, user_id, device, capabilities, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.id, rec.kind, rec.hash, rec.user, rec.device, capabilitiesString(rec.capabilities), g.clock.Now().Unix(),
	); err != nil {
		return "", tokenRow{}, "", err
	}
	if _, err := tx.Exec(`UPDATE devices SET node_token_id = ? WHERE name = ?`, rec.id, name); err != nil {
		return "", tokenRow{}, "", err
	}
	if _, err := tx.Exec(`UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, g.clock.Now().Unix(), oldID); err != nil {
		return "", tokenRow{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return "", tokenRow{}, "", err
	}
	return plain, rec, oldID, nil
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
// 空平台与空/空白标签返回 BAD_REQUEST：空值当作通配会把无标签设备
// 全部匹配进来（correctness_empty_tag_selector_wildcard）。
func (g *Gateway) selectorCandidates(name, platform string, tags []string) ([]deviceRow, error) {
	if name != "" {
		dev, err := g.getDevice(name)
		if err != nil {
			return nil, err
		}
		return []deviceRow{*dev}, nil
	}
	if strings.TrimSpace(platform) == "" && platform != "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "platform selector must not be blank")
	}
	for _, tag := range tags {
		if strings.TrimSpace(tag) == "" {
			return nil, proto.NewError(proto.BAD_REQUEST, "tag selector must not be empty")
		}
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
		`UPDATE devices SET reported_status = ?, status = CASE WHEN disabled = 1 THEN ? ELSE ? END,
		 protocol_version = ?, boot_id = ?, last_seen = ? WHERE name = ?`,
		status, proto.DeviceDisabled, status, version, bootID, g.clock.Now().Unix(), name,
	)
	return err
}

func (g *Gateway) markOffline(name string) error {
	_, err := g.db.Exec(`UPDATE devices SET reported_status = ?, status = CASE WHEN disabled = 1 THEN ? ELSE ? END, last_seen = ? WHERE name = ?`,
		proto.DeviceOffline, proto.DeviceDisabled, proto.DeviceOffline, g.clock.Now().Unix(), name)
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

type resourceStateRow struct {
	Device   string
	Resource string
	State    string
	Reason   string
	Since    int64
	LeaseID  string
	Detail   string
}

func (g *Gateway) loadResourceStateRows() ([]resourceStateRow, error) {
	rows, err := g.db.Query(`SELECT device, resource, state, reason, since, lease_id, detail FROM resource_states ORDER BY device, resource`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []resourceStateRow
	for rows.Next() {
		var s resourceStateRow
		if err := rows.Scan(&s.Device, &s.Resource, &s.State, &s.Reason, &s.Since, &s.LeaseID, &s.Detail); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (g *Gateway) loadResourceStates() ([]lease.ResourceState, error) {
	rows, err := g.loadResourceStateRows()
	if err != nil {
		return nil, err
	}
	out := make([]lease.ResourceState, len(rows))
	for i, s := range rows {
		out[i] = lease.ResourceState{Device: s.Device, Resource: s.Resource, State: s.State}
	}
	return out, nil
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

// saveReleased 全量归还：租约行与全部资源行同时打上归还时间；产物与结果
// 的保留期重锚到实际租约结束（设计：保留到租约结束后 7 天，与证据导出
// 窗口一致）——写入时锚的 ExpiresAt 在续期超出后会在窗口内提前过期。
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
	if _, err := tx.Exec(`UPDATE files SET expire_at = ? WHERE lease_id = ? AND kind IN ('output', 'result')`,
		l.ReleasedAt.Unix()+int64(proto.ArtifactRetention/time.Second), l.ID); err != nil {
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
	// CreatedAt 是接收时刻的 Unix 秒（evidence 操作列表的时间戳）。
	CreatedAt int64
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
		`SELECT token_id, call_id, dispatch_id, params_hash, lease_id, device, resource, tool, params, status, result, error, created_at FROM calls WHERE token_id = ? AND call_id = ?`,
		tokenID, callID,
	)
	var c callRow
	if err := row.Scan(&c.TokenID, &c.CallID, &c.DispatchID, &c.ParamsHash, &c.LeaseID, &c.Device, &c.Resource, &c.Tool, &c.Params, &c.Status, &c.Result, &c.Err, &c.CreatedAt); err != nil {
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

// listCallsByLease 返回租约名下的全部调用行（evidence 导出的操作列表）。
func (g *Gateway) listCallsByLease(leaseID string) ([]*callRow, error) {
	rows, err := g.db.Query(
		`SELECT token_id, call_id, dispatch_id, params_hash, lease_id, device, resource, tool, params, status, result, error, created_at
		 FROM calls WHERE lease_id = ? ORDER BY created_at, call_id`, leaseID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*callRow
	for rows.Next() {
		var c callRow
		if err := rows.Scan(&c.TokenID, &c.CallID, &c.DispatchID, &c.ParamsHash, &c.LeaseID, &c.Device, &c.Resource, &c.Tool, &c.Params, &c.Status, &c.Result, &c.Err, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// listFilesByLease 返回绑定到租约的文件元数据（evidence 导出的文件清单：
// 上传 SHA-256、产物、结果文件）。字节由 evidence 流式附在 tar 里。
func (g *Gateway) listFilesByLease(leaseID string) ([]*fileRow, error) {
	rows, err := g.db.Query(
		`SELECT id, user_id, name, sha256, size, executable, device, resource, lease_id, kind, created_at, expire_at
		 FROM files WHERE lease_id = ? ORDER BY created_at, id`, leaseID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fileRow
	for rows.Next() {
		var f fileRow
		var exec int
		if err := rows.Scan(&f.ID, &f.UserID, &f.Name, &f.SHA256, &f.Size, &exec, &f.Device, &f.Resource, &f.LeaseID, &f.Kind, &f.CreatedAt, &f.ExpireAt); err != nil {
			return nil, err
		}
		f.Executable = exec != 0
		out = append(out, &f)
	}
	return out, rows.Err()
}

// previousLeaseOfResource 查同设备同资源上早于指定租约的最新一条租约，
// 供 evidence 标注「上一租约是否正常结束」（released_at 非空即正常）。
func (g *Gateway) previousLeaseOfResource(leaseID, device, resource string, createdBefore int64) (*lease.Lease, error) {
	leases, err := g.queryLeases(
		`WHERE device = ? AND id != ? AND created_at <= ? ORDER BY created_at DESC, id DESC LIMIT 1`,
		device, leaseID, createdBefore,
	)
	if err != nil {
		return nil, err
	}
	for _, l := range leases {
		for _, rh := range l.Resources {
			if rh.Name == resource {
				return l, nil
			}
		}
	}
	return nil, nil
}

// cancelRunningCall 条件取消：只在调用仍 RUNNING 时标 FAILED(CANCELED)，
// 结果已落库（终态）后不覆盖。返回是否命中。唯一消费者是 call cancel 端点。
func (g *Gateway) cancelRunningCall(tokenID, callID string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	res, err := g.db.Exec(
		`UPDATE calls SET status = ?, result = NULL, error = ? WHERE token_id = ? AND call_id = ? AND status = ?`,
		proto.CallFailed, "CANCELED", tokenID, callID, proto.CallRunning,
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

// updateCallByDispatch 按 dispatch_id 把「结果未落库」的调用更新为真实结果
// 或 LOST：RESULT_UNKNOWN（网关放弃等待）与 RUNNING（wait=false 异步发起，
// MCP device_exec）都视为未落。返回是否更新；无行或其他终态时不覆盖。
// 用于节点断连重连后上报的结果：RESULT_UNKNOWN 不是终态，节点上报后变成
// 真实结果。expired=true（节点缓存已过期的上报）只把未落库的行定为 LOST；
// 新鲜上报还允许把 LOST 改回真实结果——节点重启时网关先批量定 LOST，
// 节点随后上报的缓存真实结果写不进去会把它永久埋成 LOST（设计：重连上报
// 后恢复真实结果）。
func (g *Gateway) updateCallByDispatch(dispatchID, status, result, errText string, expired bool) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var res sql.Result
	var err error
	if expired {
		res, err = g.db.Exec(
			`UPDATE calls SET status = ?, result = ?, error = ? WHERE dispatch_id = ? AND status IN (?, ?)`,
			status, nullIfEmpty(result), nullIfEmpty(errText), dispatchID, proto.CallUnknown, proto.CallRunning,
		)
	} else {
		res, err = g.db.Exec(
			`UPDATE calls SET status = ?, result = ?, error = ? WHERE dispatch_id = ? AND status IN (?, ?, ?)`,
			status, nullIfEmpty(result), nullIfEmpty(errText), dispatchID, proto.CallUnknown, proto.CallRunning, proto.LOST,
		)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// updateCallUnlessCanceled 条件落库：行已是 FAILED 且 error 为 CANCELED
// 时不覆盖（cancel 接口已答已取消，节点真实结果若在 cancelRunningCall 与
// 等待方被唤醒之间到达，不得把行改写回成功），返回是否落库。条件写在
// SQL 里，不做先读后写。唯一消费者是 finishCall/abandonCall 的收尾落库；
// 其他路径（下发失败置 RESULT_UNKNOWN）保持 updateCall 不变。
func (g *Gateway) updateCallUnlessCanceled(tokenID, callID, status, result, errText string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	res, err := g.db.Exec(
		`UPDATE calls SET status = ?, result = ?, error = ? WHERE token_id = ? AND call_id = ? AND NOT (status = ? AND error = ?)`,
		status, nullIfEmpty(result), nullIfEmpty(errText), tokenID, callID, proto.CallFailed, "CANCELED",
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
