package gateway

import (
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// callStatusStore 让设备移除把调用收敛与移除写在同一事务里。
// 其它迁移直接在 *sql.DB 上提交。
type callStatusStore interface {
	Query(string, ...any) (*sql.Rows, error)
}

// transitionCalls 是 insert 之外唯一的调用状态写入口。来源必须是合法的
// 中间态；未命中表示调用不存在或已被并发迁移，调用方按自己的幂等契约处理。
// scope 必须是调用方写死的 SQL 谓词，外部数据一律经参数传入。
func transitionCalls(db callStatusStore, status, result, reason string, from []string, scope string, args ...any) ([]string, error) {
	terminal := status == proto.CallSucceeded || status == proto.CallFailed || status == proto.PARTIAL || status == proto.LOST
	if len(from) == 0 || (!terminal && status != proto.CallUnknown) {
		return nil, proto.NewError(proto.INTERNAL, "illegal call status transition")
	}
	params := []any{status, nullIfEmpty(result), nullIfEmpty(reason)}
	for _, source := range from {
		if source != proto.CallRunning && !(source == proto.CallUnknown && terminal) {
			return nil, proto.NewError(proto.INTERNAL, "illegal call source status")
		}
		params = append(params, source)
	}
	marks := strings.Repeat("?,", len(from)-1) + "?"
	rows, err := db.Query(`UPDATE calls SET status = ?, result = ?, error = ?
		WHERE status IN (`+marks+`) AND (`+scope+`) RETURNING dispatch_id`, append(params, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var changed []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		changed = append(changed, id)
	}
	return changed, rows.Err()
}

// reconcileCallStatuses 用单条条件 UPDATE 做差集；整个 hello 列表只占一个
// SQL 绑定参数，不受 SQLite 变量个数限制。空集用于设备移除。
func reconcileCallStatuses(db callStatusStore, device string, unfinished []string) ([]string, error) {
	if unfinished == nil {
		unfinished = []string{}
	}
	ids, err := json.Marshal(unfinished)
	if err != nil {
		return nil, err
	}
	return transitionCalls(db, proto.LOST, "", proto.LOST, []string{proto.CallRunning, proto.CallUnknown},
		`device = ? AND dispatch_id NOT IN (SELECT value FROM json_each(?))`, device, string(ids))
}

// cancelRunningCall 只取消仍 RUNNING 或 RESULT_UNKNOWN 的调用，数据库提交后唤醒等待方，
// 无论设备是否在线。返回是否命中；终态不能被取消覆盖。
func (g *Gateway) cancelRunningCall(tokenID, callID string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ids, err := transitionCalls(g.db, proto.CallFailed, "", "CANCELED", []string{proto.CallRunning, proto.CallUnknown}, `token_id = ? AND call_id = ?`, tokenID, callID)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		g.deliverCallLocked(proto.WSMessage{DispatchID: id, Status: proto.CallFailed, Error: "CANCELED"})
	}
	return len(ids) > 0, nil
}

// updateCallByDispatchLocked 记录回收中止带来的真实终态，不覆盖已落库的终态。
// 调用方持有 g.mu。
func (g *Gateway) updateCallByDispatchLocked(dispatchID, status string) (bool, error) {
	if status != proto.CallFailed || dispatchID == "" {
		return false, proto.NewError(proto.BAD_REQUEST, "invalid aborted call result")
	}
	ids, err := transitionCalls(g.db, status, "", "", []string{proto.CallRunning, proto.CallUnknown}, `dispatch_id = ?`, dispatchID)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		g.deliverCallLocked(proto.WSMessage{DispatchID: id, Status: status})
	}
	return len(ids) > 0, nil
}
