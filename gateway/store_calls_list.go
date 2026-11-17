package gateway

import (
	"database/sql"
	"strings"
)

type adminCallRow struct {
	CallID     string `json:"call_id"`
	LeaseID    string `json:"lease_id"`
	Device     string `json:"device"`
	Resource   string `json:"resource"`
	Tool       string `json:"tool"`
	Status     string `json:"status"`
	CreatedAt  int64  `json:"created_at"`
	HolderUser string `json:"holder_user"`
	ParamsHash string `json:"params_hash"`
}

// listAdminCalls exposes only the redacted fields intended for administrators.
func (g *Gateway) listAdminCalls(device string, hasDevice bool, since int64, hasSince bool, limit int) ([]adminCallRow, error) {
	conditions := make([]string, 0, 2)
	args := make([]any, 0, 3)
	if hasDevice {
		conditions = append(conditions, "c.device = ?")
		args = append(args, device)
	}
	if hasSince {
		conditions = append(conditions, "c.created_at >= ?")
		args = append(args, since)
	}
	query := `SELECT c.call_id, c.lease_id, c.device, c.resource, c.tool, c.status, c.created_at, t.user_id, c.params_hash
		FROM calls c LEFT JOIN tokens t ON t.id = c.token_id`
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY c.created_at DESC, c.call_id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := g.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]adminCallRow, 0)
	for rows.Next() {
		var row adminCallRow
		var holder sql.NullString
		if err := rows.Scan(&row.CallID, &row.LeaseID, &row.Device, &row.Resource, &row.Tool, &row.Status, &row.CreatedAt, &holder, &row.ParamsHash); err != nil {
			return nil, err
		}
		if holder.Valid {
			row.HolderUser = holder.String
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
