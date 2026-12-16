package gateway

import (
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(fileRoutes()...) }

var nodeOnly = require(proto.KindNode)

func fileRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/files", kinds: agentOnly, fn: handleFilePut},
		{method: "GET", path: "/v1/files/{id}", kinds: agentOrAdmin, fn: handleFileGet},
		{method: "GET", path: "/v1/node/files/{id}", kinds: nodeOnly, fn: handleNodeFileGet},
		{method: "POST", path: "/v1/node/files", kinds: nodeOnly, fn: handleNodeFilePut},
		{method: "POST", path: "/v1/node/results", kinds: nodeOnly, fn: handleNodeResultPut},
	}
}

// handleFilePut 上传临时文件：文件归属上传者的 User，保留 24 小时。
// 名字只取最后一段由 CLI 完成，这里校验非法字符（INVALID_FILE_NAME）。
func handleFilePut(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("name")
	if !proto.ValidFileName(name) {
		writeErr(w, proto.NewError(proto.INVALID_FILE_NAME, "invalid file name"))
		return
	}
	if r.ContentLength < 0 {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "content-length required"))
		return
	}
	g.mu.Lock()
	l, err := g.holderLease(q.Get("lease"), id)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if err := lease.CheckUsable(g.clock.Now().UTC(), l); err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	resource := q.Get("resource")
	if resource == "" {
		if len(l.Resources) > 1 {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.BAD_REQUEST, "resource required for multi-resource lease"))
			return
		}
		resources := lease.ActiveResources(l)
		if len(resources) != 1 {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.BAD_REQUEST, "lease must have exactly one active resource"))
			return
		}
		resource = resources[0]
	}
	if !heldResource(l, resource) {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "resource does not belong to lease"))
		return
	}
	fileID, err := proto.NewID("f_")
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	allowed, err := g.reserveFileLocked(fileID, r.ContentLength)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	defer g.releaseFileReservation(fileID)
	g.mu.Unlock()

	sha, size, err := g.writeUploadedContent(fileID, r.Body, allowed)
	if err != nil {
		writeErr(w, err)
		return
	}
	now := g.clock.Now().Unix()
	rec := fileRow{
		ID:         fileID,
		UserID:     id.user,
		Name:       name,
		SHA256:     sha,
		Size:       size,
		Executable: q.Get("executable") == "true",
		Device:     l.Device,
		Resource:   resource,
		LeaseID:    l.ID,
		Kind:       "input",
		CreatedAt:  now,
		ExpireAt:   now + int64(proto.TempFileRetention/time.Second),
	}
	// 复查真实写入量与插入同锁；同一套配额预留覆盖另外两条上传入口。
	g.mu.Lock()
	if err := g.checkReservedFileSizeLocked(fileID, size); err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	if err := g.insertFile(rec); err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	g.releaseFileReservationLocked(fileID)
	g.mu.Unlock()
	writeJSON(w, http.StatusOK, proto.FilePutResponse{
		FileID: fileID, SHA256: sha, Size: size, Name: name, Executable: rec.Executable,
	})
}

// handleFileGet 下载文件：agent 必须出示文件所属租约的句柄（#215）；
// 管理员豁免。校验 User 与资源白名单，管理员除外。
func handleFileGet(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	f, err := g.getFile(r.PathValue("id"))
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if f.ExpireAt <= g.clock.Now().Unix() || (f.Kind == "input" && f.ContentDeleted) {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.NOT_FOUND, "file expired"))
		return
	}
	if id.kind != proto.KindAdmin {
		l, err := g.holderLease(r.URL.Query().Get("lease"), id)
		if err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		if f.LeaseID != l.ID {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file does not belong to this lease"))
			return
		}
		if f.UserID != id.user {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file belongs to another user"))
			return
		}
		var removed string
		if err := g.db.QueryRow(`SELECT removed_device_id FROM leases WHERE id = ?`, l.ID).Scan(&removed); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		allowed := false
		if removed != "" {
			if _, err := g.authorizeHistory(id, l); err != nil {
				g.mu.Unlock()
				writeErr(w, err)
				return
			}
			for _, resource := range l.Resources {
				if f.Resource != "" && resource.Name == f.Resource && f.Device == l.Device {
					allowed = true
					break
				}
			}
		} else {
			allowed, err = g.fileResourceGranted(id.tokenID, f)
			if err != nil {
				g.mu.Unlock()
				writeErr(w, err)
				return
			}
		}
		if !allowed {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file resource is not in token whitelist"))
			return
		}
	}
	file, err := g.openFileContent(f.ID)
	g.mu.Unlock()
	if err != nil {
		writeErr(w, fileOpenError(err))
		return
	}
	defer file.Close()
	setFileHeaders(w, f)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

// handleNodeFileGet 节点拉取输入文件，流式响应；哈希由节点下载后校验。
func handleNodeFileGet(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	f, err := g.getFile(r.PathValue("id"))
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if f.ExpireAt <= g.clock.Now().Unix() || (f.Kind == "input" && f.ContentDeleted) {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.NOT_FOUND, "file expired"))
		return
	}
	if f.Device != id.device || f.Resource == "" {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file is not bound to this node resource"))
		return
	}
	leases, err := g.loadActiveLeases()
	active := false
	if err == nil {
		now := g.clock.Now().UTC()
		for _, l := range leases {
			if l.Device == id.device && heldResource(l, f.Resource) && lease.CheckUsable(now, l) == nil {
				active = true
				break
			}
		}
	}
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if !active {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file resource has no active lease on this node"))
		return
	}
	file, err := g.openFileContent(f.ID)
	g.mu.Unlock()
	if err != nil {
		writeErr(w, fileOpenError(err))
		return
	}
	defer file.Close()
	setFileHeaders(w, f)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

// handleNodeFilePut 回传调用产物；存储满由节点记为 PARTIAL。
func handleNodeFilePut(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !proto.ValidFileName(name) {
		writeErr(w, proto.NewError(proto.INVALID_FILE_NAME, "invalid file name"))
		return
	}
	handleNodeUpload(g, id, w, r, "output", name)
}

// handleNodeResultPut 回传超过 64 KiB 的调用结果，WS 只带文件引用。
func handleNodeResultPut(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	handleNodeUpload(g, id, w, r, "result", "")
}

func handleNodeUpload(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request, kind, name string) {
	if r.ContentLength < 0 {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "content-length required"))
		return
	}
	g.mu.Lock()
	c, err := g.nodeUploadCall(r.URL.Query().Get("dispatch_id"), id.device)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if c.Status != proto.CallRunning && c.Status != proto.CallUnknown {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.LEASE_EXPIRED, "upload call is no longer in flight"))
		return
	}
	if err := g.checkUploadOccupancyLocked(c); err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	user, err := g.tokenUser(c.TokenID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	fileID, err := proto.NewID("f_")
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	allowed, err := g.reserveFileLocked(fileID, r.ContentLength)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	defer g.releaseFileReservation(fileID)
	g.mu.Unlock()

	sha, size, err := g.writeUploadedContent(fileID, r.Body, allowed)
	if err != nil {
		writeErr(w, err)
		return
	}
	rec := fileRow{
		ID:        fileID,
		UserID:    user,
		Name:      name,
		SHA256:    sha,
		Size:      size,
		Device:    c.Device,
		Resource:  c.Resource,
		LeaseID:   c.LeaseID,
		Kind:      kind,
		CreatedAt: g.clock.Now().Unix(),
	}
	if kind == "result" {
		rec.Name = safeFileName("result-"+c.CallID, "result-"+fileID)
		// 引用展开只认节点为本次调用上传的结果文件。
		rec.CallID = c.CallID
	}
	// 内容写盘期间资源可能已回到可授予，或调用已落终态。
	g.mu.Lock()
	if err := g.checkReservedFileSizeLocked(fileID, size); err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	if err := g.insertCallUploadLocked(rec, c); err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	g.releaseFileReservationLocked(fileID)
	g.mu.Unlock()
	writeJSON(w, http.StatusOK, proto.FilePutResponse{
		FileID: fileID, SHA256: sha, Size: size, Name: rec.Name,
	})
}

func setFileHeaders(w http.ResponseWriter, f *fileRow) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-ARU-File-Name", url.QueryEscape(f.Name))
	w.Header().Set("X-ARU-SHA256", f.SHA256)
	w.Header().Set("X-ARU-Size", strconv.FormatInt(f.Size, 10))
	if f.Executable {
		w.Header().Set("X-ARU-Executable", "1")
	}
}

func (g *Gateway) writeUploadedContent(id string, body io.ReadCloser, limit int64) (string, int64, error) {
	defer body.Close()
	readLimit := limit
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	sha, size, err := g.writeFileContent(id, io.LimitReader(body, readLimit))
	if err != nil {
		return "", 0, err
	}
	if limit < math.MaxInt64 && size > limit {
		_ = g.removeFileContent(id)
		return "", 0, proto.NewError(proto.STORAGE_FULL, "storage limit exceeded")
	}
	return sha, size, nil
}

func fileOpenError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return proto.NewError(proto.NOT_FOUND, "file content not found")
	}
	return proto.NewError(proto.INTERNAL, "file content unreadable")
}
