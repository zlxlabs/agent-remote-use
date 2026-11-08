package gateway

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// fileRow 是 files 表的一行，也是文件存储的元数据。
// kind: input（Agent 上传）、output（节点回传的租约产物）、result（超限调用结果）。
// CallID 只在 kind=result 时非空：节点经 /v1/node/results?call_id= 上传时写入，
// 是「文件就是节点为本次调用上传的结果文件」的绑定证据。
type fileRow struct {
	ID         string
	UserID     string
	Name       string
	SHA256     string
	Size       int64
	Executable bool
	Device     string
	Resource   string
	LeaseID    string
	CallID     string
	Kind       string
	CreatedAt  int64
	ExpireAt   int64
}

func (g *Gateway) filesDir() string { return filepath.Join(g.dir, "files") }

func (g *Gateway) insertFile(f fileRow) error {
	_, err := g.db.Exec(
		`INSERT INTO files(id, user_id, name, sha256, size, executable, device, resource, lease_id, call_id, kind, created_at, expire_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.ID, f.UserID, f.Name, f.SHA256, f.Size, boolInt(f.Executable), f.Device, f.Resource, f.LeaseID, f.CallID, f.Kind, f.CreatedAt, f.ExpireAt,
	)
	return err
}

func (g *Gateway) getFile(id string) (*fileRow, error) {
	row := g.db.QueryRow(
		`SELECT id, user_id, name, sha256, size, executable, device, resource, lease_id, call_id, kind, created_at, expire_at
		 FROM files WHERE id = ?`, id,
	)
	var f fileRow
	var exec int
	if err := row.Scan(&f.ID, &f.UserID, &f.Name, &f.SHA256, &f.Size, &exec, &f.Device, &f.Resource, &f.LeaseID, &f.CallID, &f.Kind, &f.CreatedAt, &f.ExpireAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, proto.NewError(proto.NOT_FOUND, "file not found")
		}
		return nil, err
	}
	f.Executable = exec != 0
	return &f, nil
}

func (g *Gateway) storageUsed() (int64, error) {
	var used int64
	err := g.db.QueryRow(`SELECT COALESCE(SUM(size), 0) FROM files WHERE expire_at > ?`, g.clock.Now().Unix()).Scan(&used)
	return used, err
}

func (g *Gateway) deleteFileRow(id string) error {
	_, err := g.db.Exec(`DELETE FROM files WHERE id = ?`, id)
	return err
}

// tokenUser 取令牌归属的 User（产物与结果文件按租约/调用归属 User）。
func (g *Gateway) tokenUser(tokenID string) (string, error) {
	var u string
	err := g.db.QueryRow(`SELECT user_id FROM tokens WHERE id = ?`, tokenID).Scan(&u)
	if err == sql.ErrNoRows {
		return "", proto.NewError(proto.NOT_FOUND, "token not found")
	}
	return u, err
}

// getCallByDevice 按调用 ID 与设备唯一定位调用行：产物/结果回传只有节点令牌，
// 不知道调用者的 token_id，用节点设备收窄。
func (g *Gateway) getCallByDevice(callID, device string) (*callRow, error) {
	row := g.db.QueryRow(
		`SELECT token_id, call_id, params_hash, lease_id, device, resource, tool, params, status, result, error, created_at
		 FROM calls WHERE call_id = ? AND device = ? ORDER BY created_at DESC LIMIT 1`,
		callID, device,
	)
	var c callRow
	if err := row.Scan(&c.TokenID, &c.CallID, &c.ParamsHash, &c.LeaseID, &c.Device, &c.Resource, &c.Tool, &c.Params, &c.Status, &c.Result, &c.Err, &c.CreatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, proto.NewError(proto.NOT_FOUND, "call not found")
		}
		return nil, err
	}
	return &c, nil
}

// writeFileContent 把上传内容流式写入文件存储并计算 SHA-256。
// 写入中途失败时删除半截文件，错误上抛。
func (g *Gateway) writeFileContent(id string, r io.Reader) (string, int64, error) {
	if err := os.MkdirAll(g.filesDir(), 0o700); err != nil {
		return "", 0, err
	}
	path := filepath.Join(g.filesDir(), id)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(f, h), r)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", 0, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

func (g *Gateway) openFileContent(id string) (*os.File, error) {
	return os.Open(filepath.Join(g.filesDir(), id))
}

func (g *Gateway) removeFileContent(id string) error {
	return os.Remove(filepath.Join(g.filesDir(), id))
}

// cleanupExpiredFiles 删除过期文件及其行。Windows 上打开中的文件删除会失败：
// 保留该行，下次清理再试，不中断其余文件的清理。
func (g *Gateway) cleanupExpiredFiles(now time.Time) (int, error) {
	rows, err := g.db.Query(`SELECT id FROM files WHERE expire_at <= ?`, now.Unix())
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	removed := 0
	for _, id := range ids {
		if err := g.removeFileContent(id); err != nil && !os.IsNotExist(err) {
			proto.Log("-", "-", "-", "cleanup file busy id="+id+" err="+err.Error())
			continue
		}
		if err := g.deleteFileRow(id); err != nil {
			proto.Log("-", "-", "-", "cleanup row id="+id+" err="+err.Error())
			continue
		}
		removed++
	}
	return removed, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
