package gateway

import (
	"database/sql"
	"net/http"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type tokenRow struct {
	id     string
	kind   string
	hash   string
	user   string
	device string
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
	_, err := g.db.Exec(
		`INSERT INTO tokens(id, kind, hash, user_id, device, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		rec.id, rec.kind, rec.hash, rec.user, rec.device, g.clock.Now().Unix(),
	)
	return err
}

func (g *Gateway) lookupToken(plain string) (*identity, error) {
	if plain == "" {
		return nil, proto.NewError(proto.UNAUTHORIZED, "missing token")
	}
	row := g.db.QueryRow(
		`SELECT id, kind, user_id, device, revoked_at FROM tokens WHERE hash = ?`,
		hashToken(plain),
	)
	var id identity
	var revoked sql.NullInt64
	if err := row.Scan(&id.tokenID, &id.kind, &id.user, &id.device, &revoked); err != nil {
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

func (g *Gateway) authenticate(r *http.Request, kinds []string) (*identity, error) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(h, prefix) {
		return nil, proto.NewError(proto.UNAUTHORIZED, "bearer token required")
	}
	id, err := g.lookupToken(strings.TrimPrefix(h, prefix))
	if err != nil {
		return nil, err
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

func (g *Gateway) revokeToken(id string) error {
	res, err := g.db.Exec(`UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, g.clock.Now().Unix(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return proto.NewError(proto.NOT_FOUND, "token not found")
	}
	return nil
}

func (g *Gateway) listTokens() ([]map[string]any, error) {
	rows, err := g.db.Query(`SELECT id, kind, user_id, device, revoked_at, created_at FROM tokens ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id, kind, user, device string
		var revoked sql.NullInt64
		var created int64
		if err := rows.Scan(&id, &kind, &user, &device, &revoked, &created); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id":         id,
			"kind":       kind,
			"user":       user,
			"device":     device,
			"revoked":    revoked.Valid,
			"created_at": created,
		})
	}
	return out, rows.Err()
}
