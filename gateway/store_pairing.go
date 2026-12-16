package gateway

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	pairingOpen       = "open"
	pairingPending    = "pending"
	pairingApproved   = "approved"
	pairingConsumed   = "consumed"
	pairingRejected   = "rejected"
	pairingExpired    = "expired"
	pairingFailed     = "failed"
	pairingMaxFail    = 5
	pairingDefaultTTL = 600
	pairingApproveTTL = 30 * 60
)

var pairingRejectedErr = proto.NewError(proto.PAIRING_REJECTED, "pairing rejected")

type pairingRow struct {
	ID           string
	SecretHash   sql.NullString
	GrantTokenID string
	State        string
	CreatedAt    int64
	ExpiresAt    int64
	// ApproveDeadline is the pending approval deadline, then the approved collect deadline.
	ApproveDeadline   sql.NullInt64
	Failures          int
	SessionKeyHash    sql.NullString
	DeviceName        sql.NullString
	Platform          sql.NullString
	OfferedResources  sql.NullString
	ApprovedResources sql.NullString
	Device            sql.NullString
	NodeTokenID       sql.NullString
	ReplaceDevice     sql.NullString
}

const pairingColumns = `id, secret_hash, grant_token_id, state, created_at, expires_at, approve_deadline, failures, session_key_hash, device_name, platform, offered_resources, approved_resources, device, node_token_id, replace_device`

func scanPairing(s rowScanner) (*pairingRow, error) {
	var p pairingRow
	if err := s.Scan(&p.ID, &p.SecretHash, &p.GrantTokenID, &p.State, &p.CreatedAt, &p.ExpiresAt,
		&p.ApproveDeadline, &p.Failures, &p.SessionKeyHash, &p.DeviceName, &p.Platform,
		&p.OfferedResources, &p.ApprovedResources, &p.Device, &p.NodeTokenID, &p.ReplaceDevice); err != nil {
		return nil, err
	}
	return &p, nil
}

func insertTokenRow(tx *sql.Tx, rec tokenRow, now int64) error {
	_, err := tx.Exec(
		`INSERT INTO tokens(id, kind, hash, user_id, device, capabilities, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.id, rec.kind, rec.hash, rec.user, rec.device, capabilitiesString(rec.capabilities), now,
	)
	return err
}

func insertDeviceRow(tx *sql.Tx, name, tokenID string, now int64) error {
	_, err := tx.Exec(
		`INSERT INTO devices(name, node_token_id, status, created_at) VALUES (?, ?, ?, ?)`,
		name, tokenID, proto.DeviceOffline, now,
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
	now := g.clock.Now().Unix()
	if err := insertTokenRow(tx, rec, now); err != nil {
		return err
	}
	if err := insertDeviceRow(tx, name, rec.id, now); err != nil {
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
func (g *Gateway) rotateDeviceNodeToken(name string) (plain string, rec tokenRow, err error) {
	g.mu.Lock()
	var detached *wsSession
	defer func() {
		g.mu.Unlock()
		detached.closeRevokedToken()
	}()
	tx, err := g.db.Begin()
	if err != nil {
		return "", tokenRow{}, err
	}
	defer tx.Rollback()
	var oldID string
	if err := tx.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, name).Scan(&oldID); err != nil {
		if err == sql.ErrNoRows {
			return "", tokenRow{}, proto.NewError(proto.NOT_FOUND, "device not found")
		}
		return "", tokenRow{}, err
	}
	plain, rec, err = issueNodeTokenInTx(tx, name, oldID, g.clock.Now().Unix())
	if err != nil {
		return "", tokenRow{}, err
	}
	detached, err = g.commitNodeTokenChangeLocked(tx, name, oldID)
	if err != nil {
		return "", tokenRow{}, err
	}
	return plain, rec, nil
}

func issueNodeTokenInTx(tx *sql.Tx, device, oldID string, now int64) (plain string, rec tokenRow, err error) {
	plain, rec, err = newToken(proto.KindNode, "", device)
	if err != nil {
		return "", tokenRow{}, err
	}
	if err := insertTokenRow(tx, rec, now); err != nil {
		return "", tokenRow{}, err
	}
	if err := installNodeTokenInTx(tx, device, rec.id, oldID, now); err != nil {
		return "", tokenRow{}, err
	}
	return plain, rec, nil
}

// installNodeTokenInTx 同时结束旧代令牌和未胜出的替换候选。
func installNodeTokenInTx(tx *sql.Tx, device, newID, oldID string, now int64) error {
	if _, err := tx.Exec(`UPDATE devices SET node_token_id = ? WHERE name = ?`, newID, device); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE tokens SET revoked_at = ? WHERE revoked_at IS NULL AND id != ?
		AND (id = ? OR replaces_node_token_id = ?)`, now, newID, oldID, oldID)
	return err
}

func parseExactGrants(items []string) ([]resourceGrant, error) {
	if len(items) == 0 {
		return nil, proto.NewError(proto.BAD_REQUEST, "resources required")
	}
	return parseResourceGrants(strings.Join(items, ","))
}

func grantResourcesInTx(tx *sql.Tx, tokenID string, grants []resourceGrant) error {
	for _, grant := range grants {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO token_resources(token_id, device, resource) VALUES (?, ?, ?)`,
			tokenID, grant.device, grant.resource,
		); err != nil {
			return err
		}
	}
	return nil
}

// grantExactResources 向已有 agent 令牌追加精确 device:resource 授权。
// 第二消费者：admin token grant；第一消费者：pairing approve。
func (g *Gateway) grantExactResources(tokenID string, grants []resourceGrant) error {
	if tokenID == "" {
		return proto.NewError(proto.BAD_REQUEST, "token_id required")
	}
	if len(grants) == 0 {
		return proto.NewError(proto.BAD_REQUEST, "resources required")
	}
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireAgentTokenTx(tx, tokenID); err != nil {
		return err
	}
	if err := grantResourcesInTx(tx, tokenID, grants); err != nil {
		return err
	}
	return tx.Commit()
}

func requireAgentTokenTx(tx *sql.Tx, tokenID string) error {
	var kind string
	var revoked sql.NullInt64
	err := tx.QueryRow(`SELECT kind, revoked_at FROM tokens WHERE id = ?`, tokenID).Scan(&kind, &revoked)
	if err == sql.ErrNoRows {
		return proto.NewError(proto.BAD_REQUEST, "grant token is not an active agent token")
	}
	if err != nil {
		return err
	}
	if kind != proto.KindAgent || revoked.Valid {
		return proto.NewError(proto.BAD_REQUEST, "grant token is not an active agent token")
	}
	return nil
}

func (g *Gateway) createPairing(grantTokenID string, ttlSeconds int) (id, secret string, expiresAt int64, err error) {
	return g.createPairingWithReplace(grantTokenID, ttlSeconds, "")
}

func (g *Gateway) createPairingWithReplace(grantTokenID string, ttlSeconds int, replaceDevice string) (id, secret string, expiresAt int64, err error) {
	if ttlSeconds == 0 {
		ttlSeconds = pairingDefaultTTL
	}
	if ttlSeconds < 1 {
		return "", "", 0, proto.NewError(proto.BAD_REQUEST, "ttl_seconds must be positive")
	}
	tx, err := g.db.Begin()
	if err != nil {
		return "", "", 0, err
	}
	defer tx.Rollback()
	if err := requireAgentTokenTx(tx, grantTokenID); err != nil {
		return "", "", 0, err
	}
	if replaceDevice != "" {
		var existing string
		if err := tx.QueryRow(`SELECT name FROM devices WHERE name = ?`, replaceDevice).Scan(&existing); err == sql.ErrNoRows {
			return "", "", 0, proto.NewError(proto.BAD_REQUEST, "replace_device not found")
		} else if err != nil {
			return "", "", 0, err
		}
	}
	id, err = proto.NewID("p_")
	if err != nil {
		return "", "", 0, err
	}
	secret, err = proto.NewID("")
	if err != nil {
		return "", "", 0, err
	}
	now := g.clock.Now().Unix()
	expiresAt = now + int64(ttlSeconds)
	if _, err := tx.Exec(
		`INSERT INTO pairings(id, secret_hash, grant_token_id, state, created_at, expires_at, failures, replace_device) VALUES (?, ?, ?, ?, ?, ?, 0, ?)`,
		id, hashToken(secret), grantTokenID, pairingOpen, now, expiresAt, nullIfEmpty(replaceDevice),
	); err != nil {
		return "", "", 0, err
	}
	if err := tx.Commit(); err != nil {
		return "", "", 0, err
	}
	proto.Log("-", "-", "-", "pairing created pairing_id="+id)
	return id, secret, expiresAt, nil
}

func (g *Gateway) listPairings(id string) ([]map[string]any, error) {
	query := `SELECT p.id, p.state, p.device_name, p.platform, p.expires_at, p.approve_deadline, p.replace_device, p.offered_resources,
		COALESCE(d.node_token_id = p.node_token_id, 0), COALESCE(d.status, ''),
		(SELECT COUNT(*) FROM resource_states r WHERE r.device = d.name)
		FROM pairings p LEFT JOIN devices d ON d.name = p.device WHERE p.state IN (?, ?) ORDER BY p.created_at, p.id`
	args := []any{pairingPending, pairingApproved}
	if id != "" {
		query = `SELECT p.id, p.state, p.device_name, p.platform, p.expires_at, p.approve_deadline, p.replace_device, p.offered_resources,
			COALESCE(d.node_token_id = p.node_token_id, 0), COALESCE(d.status, ''),
			(SELECT COUNT(*) FROM resource_states r WHERE r.device = d.name)
			FROM pairings p LEFT JOIN devices d ON d.name = p.device WHERE p.id = ?`
		args = []any{id}
	}
	rows, err := g.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var p pairingRow
		var current bool
		var status string
		var count int
		if err := rows.Scan(&p.ID, &p.State, &p.DeviceName, &p.Platform, &p.ExpiresAt, &p.ApproveDeadline, &p.ReplaceDevice, &p.OfferedResources, &current, &status, &count); err != nil {
			return nil, err
		}
		now := g.clock.Now().Unix()
		expired := (p.State == pairingOpen && now >= p.ExpiresAt) || ((p.State == pairingPending || p.State == pairingApproved) && p.ApproveDeadline.Valid && now >= p.ApproveDeadline.Int64)
		entry := map[string]any{
			"credential_current": current,
			"device_status":      status,
			"resource_count":     count,
			"expired":            expired,
			"pairing_id":         p.ID,
			"state":              p.State,
			"device_name":        p.DeviceName.String,
			"platform":           p.Platform.String,
			"expires_at":         p.ExpiresAt,
		}
		if p.ReplaceDevice.Valid {
			entry["replace_device"] = p.ReplaceDevice.String
		}
		if p.ApproveDeadline.Valid {
			entry["approve_deadline"] = p.ApproveDeadline.Int64
		}
		if p.OfferedResources.Valid && p.OfferedResources.String != "" {
			var offered []string
			if err := json.Unmarshal([]byte(p.OfferedResources.String), &offered); err != nil {
				return nil, err
			}
			entry["offered_resources"] = offered
		} else {
			entry["offered_resources"] = []string{}
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id != "" && len(out) == 0 {
		return nil, proto.NewError(proto.NOT_FOUND, "pairing not found")
	}
	return out, nil
}

func dummyHashCompare(secret string) {
	_ = subtle.ConstantTimeCompare([]byte(hashToken("pairing-dummy")), []byte(hashToken(secret)))
}

func hashEqual(stored, plain string) bool {
	got := hashToken(plain)
	if len(stored) != len(got) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(got)) == 1
}

func (g *Gateway) redeemPairing(id, secret, sessionKey, deviceName, platform string, offered []string) error {
	if id == "" || secret == "" || sessionKey == "" || deviceName == "" || len(offered) == 0 {
		dummyHashCompare(secret + sessionKey)
		return pairingRejectedErr
	}
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := getPairingTx(tx, id)
	if err == pairingRejectedErr {
		dummyHashCompare(secret)
		return pairingRejectedErr
	}
	if err != nil {
		return err
	}
	now := g.clock.Now().Unix()
	if p.State != pairingOpen || now >= p.ExpiresAt {
		if p.State == pairingOpen && now >= p.ExpiresAt {
			if _, err := tx.Exec(`UPDATE pairings SET state = ? WHERE id = ?`, pairingExpired, id); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		dummyHashCompare(secret)
		return pairingRejectedErr
	}
	if !p.SecretHash.Valid {
		dummyHashCompare(secret)
		return pairingRejectedErr
	}
	if !hashEqual(p.SecretHash.String, secret) {
		return bumpPairingFailure(tx, p)
	}
	if p.ReplaceDevice.Valid && p.ReplaceDevice.String != "" && deviceName != p.ReplaceDevice.String {
		return proto.NewError(proto.BAD_REQUEST, "device_name must equal replace_device")
	}
	offeredJSON, err := json.Marshal(offered)
	if err != nil {
		return err
	}
	deadline := now + pairingApproveTTL
	if _, err := tx.Exec(
		`UPDATE pairings SET secret_hash = NULL, session_key_hash = ?, device_name = ?, platform = ?, offered_resources = ?, state = ?, approve_deadline = ? WHERE id = ? AND state = ?`,
		hashToken(sessionKey), deviceName, platform, string(offeredJSON), pairingPending, deadline, id, pairingOpen,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	proto.Log("-", "-", deviceName, "pairing redeemed pairing_id="+id)
	return nil
}

func getPairingTx(tx *sql.Tx, id string) (*pairingRow, error) {
	row := tx.QueryRow(`SELECT `+pairingColumns+` FROM pairings WHERE id = ?`, id)
	p, err := scanPairing(row)
	if err == sql.ErrNoRows {
		return nil, pairingRejectedErr
	}
	return p, err
}

func bumpPairingFailure(tx *sql.Tx, p *pairingRow) error {
	failures := p.Failures + 1
	state := p.State
	if failures >= pairingMaxFail {
		state = pairingFailed
	}
	if _, err := tx.Exec(`UPDATE pairings SET failures = ?, state = ? WHERE id = ?`, failures, state, p.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	proto.Log("-", "-", "-", "pairing rejected pairing_id="+p.ID)
	return pairingRejectedErr
}

func (g *Gateway) collectPairing(id, sessionKey string) (state, device, nodeToken string, oldTokenID string, err error) {
	if id == "" || sessionKey == "" {
		dummyHashCompare(sessionKey)
		return "", "", "", "", pairingRejectedErr
	}
	g.mu.Lock()
	var detached *wsSession
	defer func() {
		g.mu.Unlock()
		detached.closeRevokedToken()
	}()
	tx, err := g.db.Begin()
	if err != nil {
		return "", "", "", "", err
	}
	defer tx.Rollback()
	p, err := getPairingTx(tx, id)
	if err == pairingRejectedErr {
		dummyHashCompare(sessionKey)
		return "", "", "", "", pairingRejectedErr
	}
	if err != nil {
		return "", "", "", "", err
	}
	now := g.clock.Now().Unix()
	if (p.State == pairingPending || p.State == pairingApproved) && p.ApproveDeadline.Valid && now >= p.ApproveDeadline.Int64 {
		if _, err := tx.Exec(`UPDATE pairings SET state = ? WHERE id = ?`, pairingExpired, id); err != nil {
			return "", "", "", "", err
		}
		var expiredTokenID string
		if p.State == pairingApproved && p.NodeTokenID.Valid {
			expiredTokenID = p.NodeTokenID.String
			if _, err := tx.Exec(`UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, now, expiredTokenID); err != nil {
				return "", "", "", "", err
			}
		}
		detached, err = g.commitNodeTokenChangeLocked(tx, p.Device.String, expiredTokenID)
		if err != nil {
			return "", "", "", "", err
		}
		return "", "", "", "", pairingRejectedErr
	}
	if !p.SessionKeyHash.Valid {
		dummyHashCompare(sessionKey)
		return "", "", "", "", pairingRejectedErr
	}
	if !hashEqual(p.SessionKeyHash.String, sessionKey) {
		return "", "", "", "", bumpPairingFailure(tx, p)
	}
	switch p.State {
	case pairingPending:
		if err := tx.Commit(); err != nil {
			return "", "", "", "", err
		}
		return pairingPending, "", "", "", nil
	case pairingApproved:
		device = p.Device.String
		if p.ReplaceDevice.Valid && p.ReplaceDevice.String != "" {
			plain, oldID, err := stageReplacementNodeToken(tx, p, now)
			if err != nil {
				return "", "", "", "", err
			}
			if err := tx.Commit(); err != nil {
				return "", "", "", "", err
			}
			proto.Log("-", "-", device, "pairing replacement credential staged pairing_id="+id)
			return pairingApproved, device, plain, oldID, nil
		}
		// 管理端可能已独立换发；摘除的必须是设备当前令牌，而不是配对上次签发的令牌。
		var oldID string
		if err := tx.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, device).Scan(&oldID); err != nil {
			return "", "", "", "", err
		}
		plain, rec, err := issueNodeTokenInTx(tx, device, oldID, now)
		if err != nil {
			return "", "", "", "", err
		}
		if _, err := tx.Exec(`UPDATE pairings SET node_token_id = ? WHERE id = ?`, rec.id, id); err != nil {
			return "", "", "", "", err
		}
		detached, err = g.commitNodeTokenChangeLocked(tx, device, oldID)
		if err != nil {
			return "", "", "", "", err
		}
		proto.Log("-", "-", device, "pairing collect pairing_id="+id)
		return pairingApproved, device, plain, oldID, nil
	default:
		return "", "", "", "", pairingRejectedErr
	}
}

func (g *Gateway) approvePairing(id string, resources []string) (device string, err error) {
	device, _, _, err = g.approvePairingDetailed(id, resources)
	return device, err
}

func (g *Gateway) approvePairingNormal(id string, resources []string) (device string, err error) {
	if id == "" {
		return "", proto.NewError(proto.BAD_REQUEST, "pairing_id required")
	}
	if len(resources) == 0 {
		return "", proto.NewError(proto.BAD_REQUEST, "resources required for a new device")
	}
	for _, r := range resources {
		if r == "exec" || strings.HasPrefix(r, "exec:") {
			return "", proto.NewError(proto.BAD_REQUEST, "exec cannot be granted via pairing")
		}
		if r == "" {
			return "", proto.NewError(proto.BAD_REQUEST, "resources required")
		}
	}
	tx, err := g.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	p, err := getPairingTx(tx, id)
	if err != nil {
		if err == pairingRejectedErr {
			return "", proto.NewError(proto.NOT_FOUND, "pairing not found")
		}
		return "", err
	}
	if p.State != pairingPending {
		return "", proto.NewError(proto.BAD_REQUEST, "pairing is not pending")
	}
	now := g.clock.Now().Unix()
	if p.ApproveDeadline.Valid && now >= p.ApproveDeadline.Int64 {
		if _, err := tx.Exec(`UPDATE pairings SET state = ? WHERE id = ?`, pairingExpired, id); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return "", proto.NewError(proto.BAD_REQUEST, "pairing is not pending")
	}
	var offered []string
	if p.OfferedResources.Valid && p.OfferedResources.String != "" {
		if err := json.Unmarshal([]byte(p.OfferedResources.String), &offered); err != nil {
			return "", err
		}
	}
	if !resourcesSubset(resources, offered) {
		return "", proto.NewError(proto.BAD_REQUEST, "resources must be a subset of offered_resources")
	}
	device = p.DeviceName.String
	if device == "" {
		return "", proto.NewError(proto.BAD_REQUEST, "pairing has no device_name")
	}
	var existing string
	err = tx.QueryRow(`SELECT name FROM devices WHERE name = ?`, device).Scan(&existing)
	if err == nil {
		return "", proto.NewError(proto.CONFLICT, "device already exists")
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	if err := requireAgentTokenTx(tx, p.GrantTokenID); err != nil {
		return "", err
	}
	if err := insertDeviceRow(tx, device, "", now); err != nil {
		return "", err
	}
	if p.Platform.Valid && p.Platform.String != "" {
		if _, err := tx.Exec(`UPDATE devices SET platform = ? WHERE name = ?`, p.Platform.String, device); err != nil {
			return "", err
		}
	}
	grants := make([]resourceGrant, 0, len(resources))
	for _, r := range resources {
		grants = append(grants, resourceGrant{device: device, resource: r})
	}
	if err := grantResourcesInTx(tx, p.GrantTokenID, grants); err != nil {
		return "", err
	}
	approvedJSON, err := json.Marshal(resources)
	if err != nil {
		return "", err
	}
	collectDeadline := now + pairingApproveTTL
	if _, err := tx.Exec(
		`UPDATE pairings SET state = ?, approved_resources = ?, device = ?, approve_deadline = ? WHERE id = ? AND state = ?`,
		pairingApproved, string(approvedJSON), device, collectDeadline, id, pairingPending,
	); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	proto.Log("-", "-", device, "pairing approved pairing_id="+id)
	return device, nil
}

func resourcesSubset(want, offered []string) bool {
	have := make(map[string]bool, len(offered))
	for _, r := range offered {
		have[r] = true
	}
	for _, r := range want {
		if !have[r] {
			return false
		}
	}
	return true
}

func (g *Gateway) rejectPairing(id string) error {
	if id == "" {
		return proto.NewError(proto.BAD_REQUEST, "pairing_id required")
	}
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := getPairingTx(tx, id)
	if err != nil {
		if err == pairingRejectedErr {
			return proto.NewError(proto.NOT_FOUND, "pairing not found")
		}
		return err
	}
	if p.State != pairingPending && p.State != pairingOpen {
		return proto.NewError(proto.BAD_REQUEST, "pairing cannot be rejected")
	}
	if _, err := tx.Exec(`UPDATE pairings SET state = ? WHERE id = ?`, pairingRejected, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	proto.Log("-", "-", "-", "pairing rejected by admin pairing_id="+id)
	return nil
}

func (g *Gateway) markPairingConsumed(nodeTokenID, device string) error {
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	pairingID, expired, err := g.stagePairingConsume(tx, nodeTokenID)
	if err != nil || pairingID == "" {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if expired {
		proto.Log("-", "-", device, "pairing expired before consume pairing_id="+pairingID)
		return pairingRejectedErr
	}
	proto.Log("-", "-", device, "pairing consumed pairing_id="+pairingID)
	return nil
}

// stagePairingConsume 保留原有消费/过期判断，由调用方决定事务发布时机。
// expired=true 时调用方只提交过期及吊销，不再进行 hello 对账。
func (g *Gateway) stagePairingConsume(tx *sql.Tx, nodeTokenID string) (string, bool, error) {
	var pairingID string
	var deadline sql.NullInt64
	err := tx.QueryRow(
		`SELECT id, approve_deadline FROM pairings WHERE node_token_id = ? AND state = ?`,
		nodeTokenID, pairingApproved,
	).Scan(&pairingID, &deadline)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	now := g.clock.Now().Unix()
	if deadline.Valid && now >= deadline.Int64 {
		if _, err := tx.Exec(`UPDATE pairings SET state = ? WHERE id = ? AND state = ?`,
			pairingExpired, pairingID, pairingApproved); err != nil {
			return "", false, err
		}
		if _, err := tx.Exec(`UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
			now, nodeTokenID); err != nil {
			return "", false, err
		}
		return pairingID, true, nil
	}
	if _, err := tx.Exec(
		`UPDATE pairings SET state = ? WHERE id = ? AND state = ?`,
		pairingConsumed, pairingID, pairingApproved,
	); err != nil {
		return "", false, err
	}
	return pairingID, false, nil
}

func (g *Gateway) pairingState(id string) (string, error) {
	var state string
	err := g.db.QueryRow(`SELECT state FROM pairings WHERE id = ?`, id).Scan(&state)
	if err == sql.ErrNoRows {
		return "", proto.NewError(proto.NOT_FOUND, "pairing not found")
	}
	return state, err
}

func (g *Gateway) pairingGrantCount(tokenID, device, resource string) (int, error) {
	var n int
	err := g.db.QueryRow(
		`SELECT COUNT(1) FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?`,
		tokenID, device, resource,
	).Scan(&n)
	return n, err
}
