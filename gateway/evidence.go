package gateway

import (
	"archive/tar"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// aruFileRef 匹配审计参数里的 aru-file:<id> 引用（id 是不可枚举随机串）。
var aruFileRef = regexp.MustCompile(proto.FileRefPrefix + `([A-Za-z0-9_-]+)`)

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
	ExecFileUses map[string][]string `json:"exec_file_uses"`
	// AgentReported 是 Agent 自报（提交号、构建说明），单独标注、不签名。
	AgentReported map[string]string `json:"agent_reported"`
}

// handleEvidenceExport 导出证据包：记录 + 产物字节一起打包成 tar 流，
// 证据不受文件 TTL 影响（7 天内导出）。
// 权限：租约归属 User + 令牌对租约任一活跃资源有白名单，管理员除外。
func handleEvidenceExport(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	leaseID := r.PathValue("id")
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
	if id.kind != proto.KindAdmin {
		if owner != id.user {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "lease belongs to another user"))
			return
		}
		granted := false
		for _, rh := range l.Resources {
			allowed, err := g.hasResourceGrant(id.tokenID, l.Device, rh.Name)
			if err != nil {
				g.mu.Unlock()
				writeErr(w, err)
				return
			}
			if allowed {
				granted = true
				break
			}
		}
		if !granted {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "lease resource is not in token whitelist"))
			return
		}
	}
	calls, err := g.listCallsByLease(leaseID)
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
	dev, err := g.getDevice(l.Device)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	prev := map[string]any{}
	for _, rh := range l.Resources {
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
		prev[rh.Name] = map[string]any{
			"lease_id":       pl.ID,
			"ended_normally": pl.ReleasedAt != nil,
		}
	}
	g.mu.Unlock()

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
			"error":  c.Err,
			"at":     c.CreatedAt,
		})
		for _, fid := range fileRefsInParams(c.Params) {
			uses[c.CallID] = append(uses[c.CallID], fid)
		}
	}
	fileList := make([]map[string]any, 0, len(files))
	for _, f := range files {
		fileList = append(fileList, map[string]any{
			"file_id": f.ID, "name": f.Name, "sha256": f.SHA256,
			"size": f.Size, "kind": f.Kind, "device": f.Device, "resource": f.Resource,
		})
	}
	rec := evidenceRecord{
		Lease:         leaseJSON(l),
		Device:        map[string]any{"name": dev.Name, "status": dev.Status},
		Agent:         map[string]any{"user": owner, "holder_token_id": l.HolderTokenID},
		Previous:      prev,
		Operations:    ops,
		Files:         fileList,
		ExecFileUses:  uses,
		AgentReported: map[string]string{"commit": r.URL.Query().Get("commit"), "notes": r.URL.Query().Get("notes"), "source": "agent-reported, unsigned"},
	}

	// tar 流：evidence.json + files/<file_id>/<name>（产物字节）。
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	tw := tar.NewWriter(w)
	defer tw.Close()
	recJSON, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return
	}
	if err := tw.WriteHeader(&tar.Header{Name: "evidence.json", Mode: 0o600, Size: int64(len(recJSON)), ModTime: time.Now()}); err != nil {
		return
	}
	if _, err := tw.Write(recJSON); err != nil {
		return
	}
	for _, f := range files {
		file, err := g.openFileContent(f.ID)
		if err != nil {
			// 文件内容缺失（已被 TTL 清理）：记录里仍有 SHA-256 可审计。
			proto.Log("-", leaseID, l.Device, "evidence file missing id="+f.ID)
			continue
		}
		hdr := &tar.Header{
			Name: "files/" + f.ID + "/" + f.Name, Mode: 0o600,
			Size: f.Size, ModTime: time.Unix(f.CreatedAt, 0),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			file.Close()
			return
		}
		if _, err := io.Copy(tw, file); err != nil {
			file.Close()
			return
		}
		if err := file.Close(); err != nil {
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

// fileRefsInParams 收集 params 里的 aru-file:<id> 引用（哪次 exec 用了哪个
// 文件的证据链；exec 无声明的输入字段，引用直接出现在 argv 里）。
func fileRefsInParams(params string) []string {
	var out []string
	for _, m := range aruFileRef.FindAllStringSubmatch(params, -1) {
		out = append(out, m[1])
	}
	return out
}
