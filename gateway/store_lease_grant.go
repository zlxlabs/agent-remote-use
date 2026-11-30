package gateway

import (
	"database/sql"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// resourceGrantQuery 让候选过滤和租约写事务使用同一条白名单查询。
type resourceGrantQuery interface {
	QueryRow(query string, args ...any) *sql.Row
}

func resourceGrantExists(q resourceGrantQuery, tokenID, device, resource string) (bool, error) {
	var allowed bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?)`, tokenID, device, resource).Scan(&allowed)
	return allowed, err
}

func requireLeaseResourceGrant(q resourceGrantQuery, tokenID, device, resource string) error {
	allowed, err := resourceGrantExists(q, tokenID, device, resource)
	if err != nil {
		return err
	}
	if !allowed {
		return proto.NewError(proto.UNAUTHORIZED, "no matching device in token whitelist")
	}
	return nil
}
