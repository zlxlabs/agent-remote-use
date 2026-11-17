package gateway

import (
	"io"
	"net/http"
	"net/url"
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
	used, err := g.storageUsed()
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if used+int64(r.ContentLength) > g.storageLimit {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.STORAGE_FULL, "storage limit exceeded"))
		return
	}
	g.mu.Unlock()

	fileID, err := proto.NewID("f_")
	if err != nil {
		writeErr(w, err)
		return
	}
	sha, size, err := g.writeFileContent(fileID, r.Body)
	defer r.Body.Close()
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
	// 复查限额与插入同锁：并发上传都过预检时，这里保证总量不超限。
	g.mu.Lock()
	used, err = g.storageUsed()
	if err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	if used+size > g.storageLimit {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, proto.NewError(proto.STORAGE_FULL, "storage limit exceeded"))
		return
	}
	if err := g.insertFile(rec); err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	g.mu.Unlock()
	writeJSON(w, http.StatusOK, proto.FilePutResponse{
		FileID: fileID, SHA256: sha, Size: size, Name: name, Executable: rec.Executable,
	})
}

// handleFileGet 下载文件：agent 必须出示文件所属租约的句柄（#215）；
// 管理员豁免。校验 User 与资源白名单，管理员除外。
func handleFileGet(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	f, err := g.getFile(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if f.ExpireAt <= g.clock.Now().Unix() {
		writeErr(w, proto.NewError(proto.NOT_FOUND, "file expired"))
		return
	}
	if id.kind != proto.KindAdmin {
		l, err := g.holderLease(r.URL.Query().Get("lease"), id)
		if err != nil {
			writeErr(w, err)
			return
		}
		if f.LeaseID != l.ID {
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file does not belong to this lease"))
			return
		}
		if f.UserID != id.user {
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file belongs to another user"))
			return
		}
		allowed, err := g.fileResourceGranted(id.tokenID, f)
		if err != nil {
			writeErr(w, err)
			return
		}
		if !allowed {
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file resource is not in token whitelist"))
			return
		}
	}
	file, err := g.openFileContent(f.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer file.Close()
	setFileHeaders(w, f)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

// handleNodeFileGet 节点拉取输入文件，流式响应；哈希由节点下载后校验。
func handleNodeFileGet(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	f, err := g.getFile(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if f.ExpireAt <= g.clock.Now().Unix() {
		writeErr(w, proto.NewError(proto.NOT_FOUND, "file expired"))
		return
	}
	if f.Device != id.device || f.Resource == "" {
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file is not bound to this node resource"))
		return
	}
	g.mu.Lock()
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
	g.mu.Unlock()
	if err != nil {
		writeErr(w, err)
		return
	}
	if !active {
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "file resource has no active lease on this node"))
		return
	}
	file, err := g.openFileContent(f.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer file.Close()
	setFileHeaders(w, f)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

// handleNodeFilePut 回传租约产物：产物归属租约所属 User，保留到租约结束后
// 7 天（与证据导出窗口一致；PR #8 收口：保留期从租约结束起算而非写入时）。
// 节点必须声明产物所属的调用资源，且租约确实持有它；存储满返回
// STORAGE_FULL，节点把该调用记为 PARTIAL 而不是失败。
func handleNodeFilePut(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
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
	l, err := g.getLease(q.Get("lease"))
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if l.Device != id.device {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "lease belongs to another device"))
		return
	}
	resource := q.Get("resource")
	if !heldResource(l, resource) {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "lease does not hold this resource"))
		return
	}
	user, err := g.tokenUser(l.HolderTokenID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	used, err := g.storageUsed()
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if used+int64(r.ContentLength) > g.storageLimit {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.STORAGE_FULL, "storage limit exceeded"))
		return
	}
	fileID, err := proto.NewID("f_")
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	g.mu.Unlock()
	sha, size, err := g.writeFileContent(fileID, r.Body)
	defer r.Body.Close()
	if err != nil {
		writeErr(w, err)
		return
	}
	now := g.clock.Now().Unix()
	rec := fileRow{
		ID:        fileID,
		UserID:    user,
		Name:      name,
		SHA256:    sha,
		Size:      size,
		Device:    l.Device,
		Resource:  resource,
		LeaseID:   l.ID,
		Kind:      "output",
		CreatedAt: now,
		// 保留期锚定租约结束：租约结束 + 7 天，与证据导出窗口一致。
		ExpireAt: l.ExpiresAt.Unix() + int64(proto.ArtifactRetention/time.Second),
	}
	g.mu.Lock()
	used, err = g.storageUsed()
	if err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	if used+size > g.storageLimit {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, proto.NewError(proto.STORAGE_FULL, "storage limit exceeded"))
		return
	}
	// 入库与租约复核同一把锁：内容写盘期间租约可能已释放/回收资源，
	// 不复核会把产物挂到不再持有资源的租约上。
	l2, err := g.getLease(q.Get("lease"))
	if err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	if !heldResource(l2, resource) {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, proto.NewError(proto.LEASE_EXPIRED, "lease no longer holds this resource"))
		return
	}
	if err := g.insertFile(rec); err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	g.mu.Unlock()
	writeJSON(w, http.StatusOK, proto.FilePutResponse{
		FileID: fileID, SHA256: sha, Size: size, Name: name,
	})
}

// handleNodeResultPut 回传超过 64 KiB 的调用结果：结果存文件存储，
// WS call_result 里只带文件 ID 引用。结果归属调用者 User，保留到租约
// 结束后 7 天（与证据导出窗口一致）。
func handleNodeResultPut(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if r.ContentLength < 0 {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "content-length required"))
		return
	}
	g.mu.Lock()
	c, err := g.getCallByDevice(q.Get("call_id"), id.device)
	if err != nil {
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
	l, err := g.getLease(c.LeaseID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if !heldResource(l, c.Resource) {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "lease no longer holds the call resource"))
		return
	}
	used, err := g.storageUsed()
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if used+int64(r.ContentLength) > g.storageLimit {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.STORAGE_FULL, "storage limit exceeded"))
		return
	}
	fileID, err := proto.NewID("f_")
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	g.mu.Unlock()
	sha, size, err := g.writeFileContent(fileID, r.Body)
	defer r.Body.Close()
	if err != nil {
		writeErr(w, err)
		return
	}
	now := g.clock.Now().Unix()
	rec := fileRow{
		ID:       fileID,
		UserID:   user,
		Name:     "result-" + c.CallID,
		SHA256:   sha,
		Size:     size,
		Device:   l.Device,
		Resource: c.Resource,
		LeaseID:  c.LeaseID,
		// 绑定证据：引用展开只认这份文件是节点为本次调用上传的结果文件。
		CallID:    c.CallID,
		Kind:      "result",
		CreatedAt: now,
		// 保留期锚定租约结束：租约结束 + 7 天，与证据导出窗口一致。
		ExpireAt: l.ExpiresAt.Unix() + int64(proto.ArtifactRetention/time.Second),
	}
	// 入库与租约复核同一把锁：内容写盘期间调用的租约可能已释放/回收资源。
	g.mu.Lock()
	l, err = g.getLease(c.LeaseID)
	if err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
	if !heldResource(l, c.Resource) {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, proto.NewError(proto.LEASE_EXPIRED, "lease no longer holds the call resource"))
		return
	}
	if err := g.insertFile(rec); err != nil {
		g.mu.Unlock()
		_ = g.removeFileContent(fileID)
		writeErr(w, err)
		return
	}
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
