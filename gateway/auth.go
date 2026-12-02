package gateway

import (
	"database/sql"
	"net/http"
	"sort"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type resourceGrant struct {
	device   string
	resource string
}

type tokenRow struct {
	id        string
	kind      string
	hash      string
	user      string
	device    string
	resources []resourceGrant
	// capabilities 是令牌显式声明的非默认能力（raw/exec）；ui 隐含存在。
	capabilities []string
}

func parseResourceGrants(value string) ([]resourceGrant, error) {
	if value == "" {
		return nil, nil
	}
	grants := make([]resourceGrant, 0)
	seen := make(map[resourceGrant]bool)
	for _, entry := range strings.Split(value, ",") {
		parts := strings.SplitN(entry, ":", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" ||
			strings.TrimSpace(entry) != entry || strings.Contains(parts[0], "*") || strings.Contains(parts[1], "*") {
			return nil, proto.NewError(proto.BAD_REQUEST, "resources must be exact device:resource entries")
		}
		grant := resourceGrant{device: parts[0], resource: parts[1]}
		if !seen[grant] {
			grants = append(grants, grant)
			seen[grant] = true
		}
	}
	sort.Slice(grants, func(i, j int) bool {
		if grants[i].device == grants[j].device {
			return grants[i].resource < grants[j].resource
		}
		return grants[i].device < grants[j].device
	})
	return grants, nil
}

func newToken(kind, user, device string) (plain string, rec tokenRow, err error) {
	id, err := proto.NewID("tok_")
	if err != nil {
		return "", tokenRow{}, err
	}
	secret, err := proto.NewID("")
	if err != nil {
		return "", tokenRow{}, err
	}
	plain = "aru_" + kind + "_" + secret
	rec = tokenRow{
		id:     id,
		kind:   kind,
		hash:   hashToken(plain),
		user:   user,
		device: device,
	}
	return plain, rec, nil
}

func (g *Gateway) insertToken(rec tokenRow) error {
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`INSERT INTO tokens(id, kind, hash, user_id, device, capabilities, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.id, rec.kind, rec.hash, rec.user, rec.device, capabilitiesString(rec.capabilities), g.clock.Now().Unix(),
	); err != nil {
		return err
	}
	for _, grant := range rec.resources {
		if _, err := tx.Exec(`INSERT INTO token_resources(token_id, device, resource) VALUES (?, ?, ?)`, rec.id, grant.device, grant.resource); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (g *Gateway) lookupToken(plain string) (*identity, error) {
	if plain == "" {
		return nil, proto.NewError(proto.UNAUTHORIZED, "missing token")
	}
	row := g.db.QueryRow(
		`SELECT id, kind, user_id, device, capabilities, revoked_at FROM tokens WHERE hash = ?`,
		hashToken(plain),
	)
	var id identity
	var revoked sql.NullInt64
	if err := row.Scan(&id.tokenID, &id.kind, &id.user, &id.device, &id.capabilities, &revoked); err != nil {
		if err == sql.ErrNoRows {
			return nil, proto.NewError(proto.UNAUTHORIZED, "unknown token")
		}
		return nil, err
	}
	if revoked.Valid {
		return nil, proto.NewError(proto.UNAUTHORIZED, "revoked token")
	}
	return &id, nil
}

// lookupTokenByID 按 token ID 查令牌（call result 跨令牌校验 User 用）。
func (g *Gateway) lookupTokenByID(id string) (*identity, error) {
	row := g.db.QueryRow(`SELECT id, kind, user_id, device, revoked_at FROM tokens WHERE id = ?`, id)
	var out identity
	var revoked sql.NullInt64
	if err := row.Scan(&out.tokenID, &out.kind, &out.user, &out.device, &revoked); err != nil {
		if err == sql.ErrNoRows {
			return nil, proto.NewError(proto.NOT_FOUND, "token not found")
		}
		return nil, err
	}
	return &out, nil
}

// findCallForIdentity 按调用 ID 找当前身份可见的调用：去重键是
// （令牌 + call_id），同 User 的多令牌可能各有一条同名行——先用完整调用
// 标识定位调用者自己令牌名下的行；跨令牌查找时校验全部可见候选，
// 恰好一条返回该行，多于一条报歧义错误；lookupTokenByID 失败直接上抛。
func (g *Gateway) findCallForIdentity(callID string, id *identity) (*callRow, error) {
	rows, err := g.db.Query(
		`SELECT token_id, call_id, dispatch_id, params_hash, lease_id, device, resource, tool, params, status, result, error, created_at FROM calls WHERE call_id = ?`,
		callID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []*callRow
	for rows.Next() {
		var c callRow
		if err := rows.Scan(&c.TokenID, &c.CallID, &c.DispatchID, &c.ParamsHash, &c.LeaseID, &c.Device, &c.Resource, &c.Tool, &c.Params, &c.Status, &c.Result, &c.Err, &c.CreatedAt); err != nil {
			return nil, err
		}
		candidates = append(candidates, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 第一优先：调用者自己令牌名下的行（完整调用标识精确命中）。
	for _, c := range candidates {
		if c.TokenID == id.tokenID {
			return c, nil
		}
	}
	denied := false
	var visible []*callRow
	for _, c := range candidates {
		owner, err := g.lookupTokenByID(c.TokenID)
		if err != nil {
			return nil, err
		}
		if id.kind != proto.KindAdmin && owner.user != id.user {
			continue
		}
		if id.kind != proto.KindAdmin {
			allowed, err := g.hasResourceGrant(id.tokenID, c.Device, c.Resource)
			if err != nil {
				return nil, err
			}
			if !allowed {
				denied = true
				continue
			}
		}
		visible = append(visible, c)
	}
	if len(visible) == 1 {
		return visible[0], nil
	}
	if len(visible) > 1 {
		return nil, proto.NewError(proto.BAD_REQUEST, "ambiguous call_id across multiple tokens")
	}
	if denied {
		return nil, proto.NewError(proto.UNAUTHORIZED, "token has no grant for the call resource")
	}
	return nil, proto.NewError(proto.NOT_FOUND, "call not found")
}

func (g *Gateway) authenticate(r *http.Request, kinds []string) (*identity, error) {
	if len(kinds) == 1 && kinds[0] == kindPairPublic {
		return &identity{kind: kindPairPublic}, nil
	}
	id, err := g.authenticateBearer(r)
	if err != nil {
		return nil, err
	}
	if id.kind == proto.KindNode {
		current, err := g.nodeTokenCurrent(id.tokenID, id.device)
		if err != nil {
			return nil, err
		}
		if !current {
			return nil, proto.NewError(proto.UNAUTHORIZED, "token is not the current node token")
		}
	}
	if len(kinds) == 0 {
		return id, nil
	}
	for _, k := range kinds {
		if id.kind == k {
			return id, nil
		}
	}
	return nil, proto.NewError(proto.UNAUTHORIZED, "token kind not allowed")
}

func (g *Gateway) authenticateBearer(r *http.Request) (*identity, error) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(h, prefix) {
		return nil, proto.NewError(proto.UNAUTHORIZED, "bearer token required")
	}
	return g.lookupToken(strings.TrimPrefix(h, prefix))
}

func (g *Gateway) revokeToken(id string) error {
	g.mu.Lock()
	var detached *wsSession
	defer func() {
		g.mu.Unlock()
		detached.closeRevokedToken()
	}()
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var kind, device string
	err = tx.QueryRow(`SELECT kind, device FROM tokens WHERE id = ? AND revoked_at IS NULL`, id).Scan(&kind, &device)
	if err != nil {
		if err == sql.ErrNoRows {
			return proto.NewError(proto.NOT_FOUND, "token not found")
		}
		return err
	}
	if _, err := tx.Exec(`UPDATE tokens SET revoked_at = ? WHERE id = ?`, g.clock.Now().Unix(), id); err != nil {
		return err
	}
	if kind != proto.KindNode {
		return tx.Commit()
	}
	detached, err = g.commitNodeTokenChangeLocked(tx, device, id)
	return err
}

// commitNodeTokenChangeLocked 将令牌变更和离线状态一起提交，再在放开 g.mu 前摘除旧会话。
// dropConn 不再负责已摘除会话的清理；调用方放锁后才关闭 WebSocket。
func (g *Gateway) commitNodeTokenChangeLocked(tx *sql.Tx, device, tokenID string) (*wsSession, error) {
	s := g.conns[device]
	if s == nil || s.tokenID != tokenID {
		return nil, tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE devices SET reported_status = ?, status = CASE WHEN disabled = 1 THEN ? ELSE ? END, last_seen = ? WHERE name = ?`,
		proto.DeviceOffline, proto.DeviceDisabled, proto.DeviceOffline, g.clock.Now().Unix(), device); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	delete(g.conns, device)
	delete(g.reclaimInFlight, device)
	g.desktopOnly[device] = false
	return s, nil
}

func (s *wsSession) closeRevokedToken() {
	if s != nil {
		proto.Log("-", "-", s.device, "node_token_revoked_disconnect")
		s.close("token revoked")
	}
}

func (g *Gateway) nodeTokenCurrent(tokenID, device string) (bool, error) {
	allowed, pairingID, err := g.nodeTokenAdmission(tokenID, device)
	return allowed && pairingID == "", err
}

// nodeTokenAdmission 区分当前令牌（可访问节点接口）与只准发 hello 的替换候选。
// 候选绑定到原令牌代际；删除/重建同名设备也不能复活它。
// 与 conns 登记配对时由调用方持有 g.mu。
func (g *Gateway) nodeTokenAdmission(tokenID, device string) (allowed bool, pairingID string, err error) {
	var current string
	var predecessor, replacement sql.NullString
	err = g.db.QueryRow(`SELECT d.node_token_id, t.replaces_node_token_id, t.replacement_pairing_id
		FROM tokens t JOIN devices d ON d.name = t.device WHERE t.id = ? AND d.name = ? AND t.revoked_at IS NULL`,
		tokenID, device).Scan(&current, &predecessor, &replacement)
	if err == sql.ErrNoRows {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if current == tokenID {
		return true, "", nil
	}
	if predecessor.Valid && predecessor.String == current && replacement.Valid {
		return true, replacement.String, nil
	}
	return false, "", nil
}

func (g *Gateway) hasResourceGrant(tokenID, device, resource string) (bool, error) {
	return resourceGrantExists(g.db, tokenID, device, resource)
}

func (g *Gateway) listTokens() ([]map[string]any, error) {
	rows, err := g.db.Query(`SELECT t.id, t.kind, t.user_id, t.device, t.capabilities, t.revoked_at, t.created_at, r.device, r.resource
		FROM tokens t LEFT JOIN token_resources r ON r.token_id = t.id
		ORDER BY t.created_at, t.id, r.device, r.resource`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	byID := make(map[string]map[string]any)
	for rows.Next() {
		var id, kind, user, device string
		var capabilities string
		var revoked sql.NullInt64
		var resourceDevice, resource sql.NullString
		var created int64
		if err := rows.Scan(&id, &kind, &user, &device, &capabilities, &revoked, &created, &resourceDevice, &resource); err != nil {
			return nil, err
		}
		entry := byID[id]
		if entry == nil {
			resources := []string{}
			entry = map[string]any{
				"id": id, "kind": kind, "user": user, "device": device,
				"capabilities": capabilities,
				"revoked":      revoked.Valid, "created_at": created, "resources": resources,
			}
			byID[id] = entry
			out = append(out, entry)
		}
		if resourceDevice.Valid {
			resources := entry["resources"].([]string)
			entry["resources"] = append(resources, resourceDevice.String+":"+resource.String)
		}
	}
	return out, rows.Err()
}
