package gateway

import (
	"archive/tar"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// evidenceRecord 是证据包的系统记录部分（设计「证据」章）：租约、设备、
// Agent 与 User、上一租约是否正常结束、操作列表、上传文件 SHA-256、
// 哪次 exec 用了哪个文件、Agent 自报。第一版不签名，信任网关。
type evidenceRecord struct {
	Lease      any              `json:"lease"`
	Device     any              `json:"device"`
	Agent      map[string]any   `json:"agent"`
	Previous   map[string]any   `json:"previous_lease_ended_normally"`
	Operations []map[string]any `json:"operations"`
	Files      []map[string]any `json:"files"`
	// ExecFileUses 从操作参数里推导的「哪次 exec 用了哪个文件」：
	// call_id -> aru-file:<id> 列表（sha256 在 Files 里按 file_id 对）。
	ExecFileUses       map[string][]string `json:"exec_file_uses"`
	FileRecordsMissing []string            `json:"file_records_missing"`
	// ReclaimStuckCalls 是节点回收失败时仍运行的调用身份；不含工具参数。
	ReclaimStuckCalls []reclaimStuckCallEvidence `json:"reclaim_stuck_calls"`
	// AgentReported 是 Agent 自报（提交号、构建说明），单独标注、不签名。
	AgentReported map[string]string `json:"agent_reported"`
}

type reclaimStuckCallEvidence struct {
	DispatchID string `json:"dispatch_id"`
	CallID     string `json:"call_id,omitempty"`
	Resource   string `json:"resource"`
	Tool       string `json:"tool"`
	StartedAt  int64  `json:"started_at"`
}

// handleEvidenceExport 导出证据包：记录 + 产物字节一起打包成 tar 流，
// 证据不受文件 TTL 影响（7 天内导出）。
// 权限：租约归属 User + 令牌对租约全部资源（包括已归还资源）有白名单，管理员除外；
// 不校验持有凭证，因此句柄形状的标识在此拆出裸租约号（#215：客户端
// 手里默认持有句柄，证据按 User 归属校验，不按持有者）。
func handleEvidenceExport(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	leaseID, _, _ := strings.Cut(r.PathValue("id"), ".")
	if leaseID == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "lease id required"))
		return
	}
	g.mu.Lock()
	l, err := g.getLease(leaseID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	owner, err := g.tokenUser(l.HolderTokenID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	removed, err := g.authorizeHistory(id, l)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	calls, err := g.listCallsByLease(leaseID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	stuckCalls, err := g.listReclaimStuckCallsByLease(leaseID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	files, err := g.listFilesByLease(leaseID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	deviceStatus := "removed"
	if !removed {
		dev, err := g.getDevice(l.Device)
		if err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		deviceStatus = dev.Status
	}
	var removedDeviceID string
	if err := g.db.QueryRow(`SELECT removed_device_id FROM leases WHERE id = ?`, leaseID).Scan(&removedDeviceID); err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	prev := map[string]any{}
	for _, rh := range l.Resources {
		if removedDeviceID == "legacy" {
			prev[rh.Name] = map[string]any{"lease_id": "", "ended_normally": nil, "note": "device generation unknown"}
			continue
		}
		pl, err := g.previousLeaseOfResource(leaseID, l.Device, rh.Name, l.CreatedAt.Unix())
		if err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		if pl == nil {
			prev[rh.Name] = map[string]any{"lease_id": "", "ended_normally": nil, "note": "no earlier lease"}
			continue
		}
		prev[rh.Name] = pl
	}

	ops := make([]map[string]any, 0, len(calls))
	uses := map[string][]string{}
	for _, c := range calls {
		ops = append(ops, map[string]any{
			"call_id":  c.CallID,
			"device":   c.Device,
			"resource": c.Resource,
			"tool":     c.Tool,
			// params 是审计存储（exec 的 secrets 已是 HMAC，argv 明文）。
			"params": json.RawMessage(nullToEmptyObj(c.Params)),
			"status": c.Status,
			"error":  c.Err.String,
			"at":     c.CreatedAt,
		})
		for _, decl := range g.decls {
			if !declarationResourceMatches(decl.Resource, c.Resource) {
				continue
			}
			for _, action := range decl.Actions {
				if action.Name == c.Tool {
					uses[c.CallID] = append(uses[c.CallID], fileRefsInParams(action.FileFields, c.Params)...)
				}
			}
		}
		if len(uses[c.CallID]) == 0 {
			delete(uses, c.CallID)
		}
	}
	stuckCallList := make([]reclaimStuckCallEvidence, 0, len(stuckCalls))
	for _, call := range stuckCalls {
		record := reclaimStuckCallEvidence{
			DispatchID: call.DispatchID,
			Resource:   call.Resource, Tool: call.Tool, StartedAt: call.StartedAt,
		}
		if call.CallID.Valid {
			record.CallID = call.CallID.String
		}
		stuckCallList = append(stuckCallList, record)
	}
	fileList := make([]map[string]any, 0, len(files))
	fileNames := make([]string, len(files))
	for i, f := range files {
		name := safeFileName(f.Name, "file-"+f.ID)
		fileNames[i] = name
		entry := map[string]any{
			"file_id": f.ID, "name": name, "sha256": f.SHA256,
			"size": f.Size, "kind": f.Kind, "device": f.Device, "resource": f.Resource,
		}
		if f.Kind == "input" && f.ContentDeleted {
			entry["content_missing"] = true
		}
		fileList = append(fileList, entry)
	}
	knownFiles := make(map[string]bool, len(files))
	for _, f := range files {
		knownFiles[f.ID] = true
	}
	missingSet := map[string]bool{}
	for _, ids := range uses {
		for _, fid := range ids {
			if !knownFiles[fid] {
				missingSet[fid] = true
			}
		}
	}
	missingRecords := make([]string, 0, len(missingSet))
	for fid := range missingSet {
		missingRecords = append(missingRecords, fid)
	}
	sort.Strings(missingRecords)
	rec := evidenceRecord{
		Lease:              leaseJSON(l),
		Device:             map[string]any{"name": l.Device, "status": deviceStatus},
		Agent:              map[string]any{"user": owner, "holder_token_id": l.HolderTokenID},
		Previous:           prev,
		Operations:         ops,
		Files:              fileList,
		ExecFileUses:       uses,
		FileRecordsMissing: missingRecords,
		ReclaimStuckCalls:  stuckCallList,
		AgentReported:      map[string]string{"commit": r.URL.Query().Get("commit"), "notes": r.URL.Query().Get("notes"), "source": "agent-reported, unsigned"},
	}

	recJSON, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.INTERNAL, err.Error()))
		return
	}
	// 写 200 前打开全部应含产物；缺文件或读失败返回 EVIDENCE_INCOMPLETE。
	opened := make([]*os.File, len(files))
	defer func() {
		for _, f := range opened {
			if f != nil {
				_ = f.Close()
			}
		}
	}()
	for i, f := range files {
		if f.Kind == "input" && f.ContentDeleted {
			continue
		}
		content, err := g.openFileContent(f.ID)
		if err != nil {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.EVIDENCE_INCOMPLETE, "evidence artifact missing or unreadable id="+f.ID))
			return
		}
		opened[i] = content
	}
	g.mu.Unlock()

	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	tw := tar.NewWriter(w)
	defer tw.Close()
	if err := tw.WriteHeader(&tar.Header{Name: "evidence.json", Mode: 0o600, Size: int64(len(recJSON)), ModTime: time.Now()}); err != nil {
		return
	}
	if _, err := tw.Write(recJSON); err != nil {
		return
	}
	for i, f := range files {
		if opened[i] == nil {
			continue
		}
		hdr := &tar.Header{
			Name: "files/" + f.ID + "/" + fileNames[i], Mode: 0o600,
			Size: f.Size, ModTime: time.Unix(f.CreatedAt, 0),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return
		}
		if _, err := io.Copy(tw, opened[i]); err != nil {
			return
		}
	}
}

func nullToEmptyObj(s string) string {
	if s == "" || s == "null" {
		return "{}"
	}
	return s
}

// fileRefsInParams 只从动作声明的输入字段提取完整文件引用。
func fileRefsInParams(fields proto.FileFieldDecl, params string) []string {
	var values map[string]json.RawMessage
	if err := json.Unmarshal([]byte(params), &values); err != nil {
		return nil
	}
	var out []string
	for _, field := range fields.Input {
		if refs, ok := proto.ParseFileRefs(values[field]); ok {
			out = append(out, refs.IDs...)
		}
	}
	for _, field := range fields.MixedInput {
		var items []string
		if err := json.Unmarshal(values[field], &items); err != nil {
			continue
		}
		for _, item := range items {
			if id, ok := proto.ParseFileRef(item); ok {
				out = append(out, id)
			}
		}
	}
	return out
}
