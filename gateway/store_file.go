package gateway

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// fileRow 是 files 表的一行，也是文件存储的元数据。
// kind: input（Agent 上传）、output（节点回传的租约产物）、result（超限调用结果）。
// CallID 只在 kind=result 时非空：节点上传时由 dispatch ID 查得，
// 是「文件就是节点为本次调用上传的结果文件」的绑定证据。
type fileRow struct {
	ID             string
	UserID         string
	Name           string
	SHA256         string
	Size           int64
	Executable     bool
	Device         string
	Resource       string
	LeaseID        string
	CallID         string
	Kind           string
	CreatedAt      int64
	ExpireAt       int64
	ContentDeleted bool
}

func (g *Gateway) filesDir() string { return filepath.Join(g.dir, "files") }

const fileInsert = `INSERT INTO files(id, user_id, name, sha256, size, executable, device, resource, lease_id, call_id, kind, created_at, expire_at)`

func (f fileRow) insertArgs() []any {
	return []any{f.ID, f.UserID, f.Name, f.SHA256, f.Size, boolInt(f.Executable), f.Device, f.Resource, f.LeaseID, f.CallID, f.Kind, f.CreatedAt, f.ExpireAt}
}

func (g *Gateway) insertFile(f fileRow) error {
	_, err := g.db.Exec(fileInsert+` VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, f.insertArgs()...)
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
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.storageUsedLocked()
}

// storageUsedLocked counts all actual stored bytes, including expired rows, database
// orphans, and bytes already written by in-flight uploads.
func (g *Gateway) storageUsedLocked() (int64, error) {
	return g.diskUsageLocked(false)
}

// quotaUsedLocked excludes partial in-flight files because reservedBytes already
// accounts for their full promised sizes until commit reconciles the actual count.
func (g *Gateway) quotaUsedLocked() (int64, error) {
	return g.diskUsageLocked(true)
}

func (g *Gateway) diskUsageLocked(excludeInFlight bool) (int64, error) {
	root := g.filesDir()
	var used int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if os.IsNotExist(err) && path == root {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if excludeInFlight && filepath.Dir(path) == root {
			if _, inFlight := g.inFlightFiles[entry.Name()]; inFlight {
				return nil
			}
		}
		sz := info.Size()
		if sz < 0 || sz > math.MaxInt64-used {
			return proto.NewError(proto.STORAGE_FULL, "storage limit exceeded")
		}
		used += sz
		return nil
	})
	return used, err
}

func checkQuotaFits(limit, used, reserved, size int64) error {
	if size < 0 {
		return proto.NewError(proto.BAD_REQUEST, "file size must be non-negative")
	}
	if limit < 0 || used < 0 || reserved < 0 || used > limit {
		return proto.NewError(proto.STORAGE_FULL, "storage limit exceeded")
	}
	rem := limit - used
	if reserved > rem || size > rem-reserved {
		return proto.NewError(proto.STORAGE_FULL, "storage limit exceeded")
	}
	return nil
}

// reserveFileLocked 原子检查磁盘占用和所有在途字节并登记清理豁免，调用方持 g.mu。
// 返回本次上传允许写入磁盘的最大剩余配额字节数。
func (g *Gateway) reserveFileLocked(id string, size int64) (int64, error) {
	used, err := g.quotaUsedLocked()
	if err != nil {
		return 0, err
	}
	if err := checkQuotaFits(g.storageLimit, used, g.reservedBytes, size); err != nil {
		return 0, err
	}
	allowed := g.storageLimit - used - g.reservedBytes
	if g.inFlightFiles == nil {
		g.inFlightFiles = make(map[string]int64)
	}
	g.reservedBytes += size
	g.inFlightFiles[id] = size
	return allowed, nil
}

// checkReservedFileSizeLocked reconciles the reservation with the written byte count before insert.
func (g *Gateway) checkReservedFileSizeLocked(id string, actual int64) error {
	if _, ok := g.inFlightFiles[id]; !ok {
		return proto.NewError(proto.INTERNAL, "file quota reservation missing")
	}
	used, err := g.quotaUsedLocked()
	if err != nil {
		return err
	}
	reserved := g.reservedBytes - g.inFlightFiles[id]
	if reserved < 0 {
		return proto.NewError(proto.INTERNAL, "file quota reservation underflow")
	}
	return checkQuotaFits(g.storageLimit, used, reserved, actual)
}

// releaseFileReservationLocked releases a reservation exactly once; caller holds g.mu.
func (g *Gateway) releaseFileReservationLocked(id string) {
	if _, ok := g.inFlightFiles[id]; !ok {
		return
	}
	g.reservedBytes -= g.inFlightFiles[id]
	delete(g.inFlightFiles, id)
}

func (g *Gateway) releaseFileReservation(id string) {
	g.mu.Lock()
	g.releaseFileReservationLocked(id)
	g.mu.Unlock()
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

// nodeUploadCall 按网关生成的 dispatch ID 定位节点所属的调用，不按持有者
// 可重用的 call_id 猜测。调用方持 g.mu。
func (g *Gateway) nodeUploadCall(dispatchID, device string) (*callRow, error) {
	if dispatchID == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "dispatch_id required")
	}
	var c callRow
	c.Device, c.DispatchID = device, dispatchID
	err := g.db.QueryRow(`SELECT token_id, call_id, lease_id, resource, status
		FROM calls WHERE dispatch_id = ? AND device = ?`, dispatchID, device).
		Scan(&c.TokenID, &c.CallID, &c.LeaseID, &c.Resource, &c.Status)
	if err == sql.ErrNoRows {
		return nil, proto.NewError(proto.NOT_FOUND, "call not found on node")
	}
	return &c, err
}

// checkUploadOccupancyLocked 复用授予/排队使用的 B1 占用来源。这里必须
// 匹配调用原租约：资源被别的租约重新占用也不能继续上传。
func (g *Gateway) checkUploadOccupancyLocked(c *callRow) error {
	holdings, err := g.loadHoldings()
	if err != nil {
		return err
	}
	for _, h := range holdings {
		if h.LeaseID == c.LeaseID && h.Device == c.Device && slices.Contains(h.Resources, c.Resource) {
			return nil
		}
	}
	return proto.NewError(proto.LEASE_EXPIRED, "call lease no longer occupies this resource")
}

// insertCallUploadLocked 在占用复核同锁内插入。调用取消和 WS 结果可不经
// g.mu 落库，故把调用状态复核与 INSERT 放在同一条 SQLite 语句内。
func (g *Gateway) insertCallUploadLocked(f fileRow, c *callRow) error {
	if err := g.checkUploadOccupancyLocked(c); err != nil {
		return err
	}
	l, err := g.getLease(c.LeaseID)
	if err != nil {
		return err
	}
	end := l.ExpiresAt
	if l.ReleasedAt != nil {
		end = *l.ReleasedAt
	}
	f.ExpireAt = end.Unix() + int64(proto.ArtifactRetention/time.Second)
	res, err := g.db.Exec(fileInsert+` SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM calls WHERE token_id = ? AND call_id = ? AND status IN (?, ?))`,
		append(f.insertArgs(), c.TokenID, c.CallID, proto.CallRunning, proto.CallUnknown)...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return proto.NewError(proto.LEASE_EXPIRED, "upload call is no longer in flight")
	}
	return nil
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
	f, err := os.Open(filepath.Join(g.filesDir(), id))
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, proto.NewError(proto.INTERNAL, "file content unreadable")
	}
	return f, nil
}

func (g *Gateway) removeFileContent(id string) error {
	return os.Remove(filepath.Join(g.filesDir(), id))
}

func safeFileName(name, fallback string) string {
	if proto.ValidFileName(name) {
		return name
	}
	sanitized := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`/\<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name)
	if proto.ValidFileName(sanitized) {
		return sanitized
	}
	if sanitized != "" && sanitized != "." && sanitized != ".." && proto.ValidFileName("file-"+sanitized) {
		return "file-" + sanitized
	}
	return fallback
}

// cleanupExpiredFiles 删除过期记录及 files/ 中无数据库记录的孤儿文件。Windows
// 上打开中的文件删除会失败：保留其行，不中断其余文件清理。在途文件受 g.mu
// 保护的登记豁免，写入完成或失败后才允许孤儿清理触及。
func (g *Gateway) cleanupExpiredFiles(now time.Time) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rows, err := g.db.Query(`SELECT id, kind FROM files WHERE expire_at <= ? AND (kind != 'input' OR content_deleted = 0)`, now.Unix())
	if err != nil {
		return 0, err
	}
	var expired []struct{ id, kind string }
	for rows.Next() {
		var item struct{ id, kind string }
		if err := rows.Scan(&item.id, &item.kind); err != nil {
			_ = rows.Close()
			return 0, err
		}
		expired = append(expired, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	removed := 0
	for _, item := range expired {
		id := item.id
		if _, inFlight := g.inFlightFiles[id]; inFlight {
			continue
		}
		if err := g.removeFileContent(id); err != nil && (item.kind == "input" || !os.IsNotExist(err)) {
			if item.kind == "input" && os.IsNotExist(err) {
				if _, err := g.db.Exec(`DELETE FROM files WHERE id = ? AND EXISTS (
                    SELECT 1 FROM leases WHERE leases.id = files.lease_id AND leases.released_at IS NOT NULL AND leases.released_at <= ?)`,
					id, now.Unix()-int64(proto.ArtifactRetention/time.Second)); err != nil {
					return removed, err
				}
				proto.Log("-", "-", "-", "cleanup input content missing id="+id)
				continue
			}
			proto.Log("-", "-", "-", "cleanup file busy id="+id+" err="+err.Error())
			continue
		}
		if _, err := g.db.Exec(`UPDATE files SET content_deleted = 1 WHERE id = ? AND kind = 'input'`, id); err != nil {
			return removed, err
		}
		if _, err := g.db.Exec(`DELETE FROM files WHERE id = ? AND kind != 'input'`, id); err != nil {
			return removed, err
		}
		removed++
	}
	if _, err := g.db.Exec(`DELETE FROM files WHERE kind = 'input' AND content_deleted = 1
		AND EXISTS (SELECT 1 FROM leases WHERE leases.id = files.lease_id AND leases.released_at IS NOT NULL AND leases.released_at <= ?)`,
		now.Unix()-int64(proto.ArtifactRetention/time.Second)); err != nil {
		return removed, err
	}
	rows, err = g.db.Query(`SELECT id FROM files`)
	if err != nil {
		return removed, err
	}
	databaseFiles := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return removed, err
		}
		databaseFiles[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return removed, err
	}
	if err := rows.Close(); err != nil {
		return removed, err
	}
	entries, err := os.ReadDir(g.filesDir())
	if os.IsNotExist(err) {
		return removed, nil
	}
	if err != nil {
		return removed, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if _, inFlight := g.inFlightFiles[entry.Name()]; inFlight {
			continue
		}
		if _, recorded := databaseFiles[entry.Name()]; recorded {
			continue
		}
		if err := os.Remove(filepath.Join(g.filesDir(), entry.Name())); err != nil && !os.IsNotExist(err) {
			proto.Log("-", "-", "-", "cleanup orphan file id="+entry.Name()+" err="+err.Error())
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
