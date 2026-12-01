package gateway

import (
	"database/sql"
	"encoding/json"
	"sort"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type pairingGrantDiff struct {
	OfferedNotGranted []string `json:"offered_not_granted"`
	GrantedNotOffered []string `json:"granted_not_offered"`
}

func (g *Gateway) approvePairingDetailed(id string, resources []string) (device string, replaced bool, diff *pairingGrantDiff, err error) {
	if id == "" {
		return "", false, nil, proto.NewError(proto.BAD_REQUEST, "pairing_id required")
	}
	var replaceDevice sql.NullString
	err = g.db.QueryRow(`SELECT replace_device FROM pairings WHERE id = ?`, id).Scan(&replaceDevice)
	if err != nil && err != sql.ErrNoRows {
		return "", false, nil, err
	}
	if err == nil && replaceDevice.Valid && replaceDevice.String != "" {
		device, diff, err = g.approveReplacementPairing(id, resources)
		return device, true, diff, err
	}
	device, err = g.approvePairingNormal(id, resources)
	return device, false, nil, err
}

func (g *Gateway) approveReplacementPairing(id string, resources []string) (device string, diff *pairingGrantDiff, err error) {
	tx, err := g.db.Begin()
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	p, err := getPairingTx(tx, id)
	if err != nil {
		if err == pairingRejectedErr {
			return "", nil, proto.NewError(proto.NOT_FOUND, "pairing not found")
		}
		return "", nil, err
	}
	if p.State != pairingPending {
		return "", nil, proto.NewError(proto.BAD_REQUEST, "pairing is not pending")
	}
	now := g.clock.Now().Unix()
	if p.ApproveDeadline.Valid && now >= p.ApproveDeadline.Int64 {
		if _, err := tx.Exec(`UPDATE pairings SET state = ? WHERE id = ?`, pairingExpired, id); err != nil {
			return "", nil, err
		}
		if err := tx.Commit(); err != nil {
			return "", nil, err
		}
		return "", nil, proto.NewError(proto.BAD_REQUEST, "pairing is not pending")
	}
	if len(resources) != 0 {
		return "", nil, proto.NewError(proto.BAD_REQUEST, "replace keeps existing grants; resources must be empty")
	}
	device = p.ReplaceDevice.String
	var platform string
	err = tx.QueryRow(`SELECT platform FROM devices WHERE name = ?`, device).Scan(&platform)
	if err == sql.ErrNoRows {
		return "", nil, proto.NewError(proto.CONFLICT, "replace device not found")
	}
	if err != nil {
		return "", nil, err
	}
	if platform != "" && platform != p.Platform.String {
		return "", nil, proto.NewError(proto.CONFLICT, "replace platform must match existing device platform")
	}
	if err := checkReplacementDeviceBusyTx(tx, device); err != nil {
		return "", nil, err
	}
	if err := requireAgentTokenTx(tx, p.GrantTokenID); err != nil {
		return "", nil, err
	}
	diff, err = pairingReplacementGrantDiff(tx, p)
	if err != nil {
		return "", nil, err
	}
	collectDeadline := now + pairingApproveTTL
	if _, err := tx.Exec(
		`UPDATE pairings SET state = ?, approved_resources = '[]', device = ?, approve_deadline = ? WHERE id = ? AND state = ?`,
		pairingApproved, device, collectDeadline, id, pairingPending,
	); err != nil {
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, err
	}
	proto.Log("-", "-", device, "pairing replacement approved pairing_id="+id)
	return device, diff, nil
}

func checkReplacementDeviceBusyTx(tx *sql.Tx, device string) error {
	var blocked bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM lease_resources WHERE device = ? AND released_at IS NULL)`, device).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return proto.NewError(proto.CONFLICT, "replace device has active or pending-reclaim lease")
	}
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM calls WHERE device = ? AND status = ?)`, device, proto.CallRunning).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return proto.NewError(proto.CONFLICT, "replace device has running call")
	}
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM resource_states WHERE device = ? AND state = ?)`, device, lease.StateQuarantined).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return proto.NewError(proto.CONFLICT, "replace device has quarantined resource")
	}
	return nil
}

func pairingReplacementGrantDiff(tx *sql.Tx, p *pairingRow) (*pairingGrantDiff, error) {
	var offered []string
	if p.OfferedResources.Valid && p.OfferedResources.String != "" {
		if err := json.Unmarshal([]byte(p.OfferedResources.String), &offered); err != nil {
			return nil, err
		}
	}
	offeredSet := make(map[string]struct{}, len(offered))
	for _, resource := range offered {
		offeredSet[resource] = struct{}{}
	}
	rows, err := tx.Query(`SELECT resource FROM token_resources WHERE token_id = ? AND device = ? ORDER BY resource`, p.GrantTokenID, p.ReplaceDevice.String)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grantedSet := make(map[string]struct{})
	for rows.Next() {
		var resource string
		if err := rows.Scan(&resource); err != nil {
			return nil, err
		}
		grantedSet[resource] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	diff := &pairingGrantDiff{
		OfferedNotGranted: make([]string, 0),
		GrantedNotOffered: make([]string, 0),
	}
	for resource := range offeredSet {
		if _, ok := grantedSet[resource]; !ok {
			diff.OfferedNotGranted = append(diff.OfferedNotGranted, resource)
		}
	}
	for resource := range grantedSet {
		if _, ok := offeredSet[resource]; !ok {
			diff.GrantedNotOffered = append(diff.GrantedNotOffered, resource)
		}
	}
	sort.Strings(diff.OfferedNotGranted)
	sort.Strings(diff.GrantedNotOffered)
	return diff, nil
}

// stageReplacementNodeToken 签发绑定到当前令牌的一枚候选，不改变当前会话。
// 已签发的凭据不再受邀请收集期限约束：节点可能已写盘但尚未连上网关。
func stageReplacementNodeToken(tx *sql.Tx, p *pairingRow, now int64) (plain, oldTokenID string, err error) {
	device := p.Device.String
	if err := checkReplacementDeviceBusyTx(tx, device); err != nil {
		return "", "", err
	}
	if err := tx.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, device).Scan(&oldTokenID); err != nil {
		return "", "", err
	}
	plain, rec, err := newToken(proto.KindNode, "", device)
	if err != nil {
		return "", "", err
	}
	if err := insertTokenRow(tx, rec, now); err != nil {
		return "", "", err
	}
	if _, err := tx.Exec(`UPDATE tokens SET replaces_node_token_id = ?, replacement_pairing_id = ? WHERE id = ?`,
		oldTokenID, p.ID, rec.id); err != nil {
		return "", "", err
	}
	return plain, oldTokenID, nil
}

// activateReplacementNodeToken 在持有 g.mu、已复核令牌和校验 hello 后，
// 与会话发布串行地提交接管。hello_ok 丢失也安全：新令牌已经由节点出示。
func (g *Gateway) activateReplacementNodeToken(device, tokenID, pairingID string) error {
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var oldID string
	if err := tx.QueryRow(`SELECT replaces_node_token_id FROM tokens WHERE id = ?`, tokenID).Scan(&oldID); err != nil {
		return err
	}
	if err := installNodeTokenInTx(tx, device, tokenID, oldID, g.clock.Now().Unix()); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE pairings SET state = ?, node_token_id = ? WHERE id = ?`, pairingConsumed, tokenID, pairingID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	proto.Log("-", "-", device, "pairing replacement activated pairing_id="+pairingID+" old_token_id="+oldID+" new_token_id="+tokenID)
	return nil
}
