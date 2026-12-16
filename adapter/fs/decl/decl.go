// Package decl 定义宿主文件系统伴随资源的声明与调用 wire 类型。
package decl

import (
	"encoding/json"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	Resource   = "fs"
	Name       = "fs"
	Capability = "fs"
)

var Declaration = proto.AdapterDecl{
	Name: Name, Resource: Resource,
	Actions: []proto.ActionDecl{
		{
			Name: "stat", Capability: Capability,
			Description: "读取绝对路径的文件系统元信息。",
			InputSchema: proto.ObjectSchema(map[string]any{
				"path": map[string]any{"type": "string", "minLength": 1},
			}, []string{"path"}, false),
			AuditPlainFields: []string{},
		},
		{
			Name: "list", Capability: Capability,
			Description: "按名称排序列举目录内容，可用 glob 过滤并通过 cursor 分页。",
			InputSchema: proto.ObjectSchema(map[string]any{
				"path":   map[string]any{"type": "string", "minLength": 1},
				"glob":   map[string]any{"type": "string"},
				"limit":  map[string]any{"type": "integer", "minimum": 0, "maximum": 1000},
				"cursor": map[string]any{"type": "string"},
			}, []string{"path"}, false),
			AuditPlainFields: []string{"limit"},
		},
		{
			Name: "pull", Capability: Capability,
			Description: "将普通文件流式快照到当前租约产物目录；结果中的 file 由节点回传并换成 aru-file ID。",
			InputSchema: proto.ObjectSchema(map[string]any{
				"path":      map[string]any{"type": "string", "minLength": 1},
				"max_bytes": map[string]any{"type": "integer", "minimum": 0},
			}, []string{"path"}, false),
			FileFields:       proto.FileFieldDecl{Output: []string{"file"}},
			AuditPlainFields: []string{"max_bytes"},
		},
		{
			Name: "push", Capability: Capability,
			Description: "将 aru-file 上传源原子写入宿主机绝对路径；默认不覆盖，覆盖必须提供匹配的 expected_version，拒绝写入 ARU DataDir；覆盖已有文件保留其普通权限位（不含 setuid/setgid/sticky，Windows 仅只读属性），新建文件使用限制性默认权限；路径末段是符号链接时拒绝，请改用 stat 返回的 resolved_path。",
			InputSchema: proto.ObjectSchema(map[string]any{
				"source":           map[string]any{"type": "string", "minLength": 1, "pattern": "^aru-file:.+$"},
				"path":             map[string]any{"type": "string", "minLength": 1},
				"if_exists":        map[string]any{"type": "string", "enum": []string{"fail", "replace"}},
				"expected_version": map[string]any{"type": "string", "minLength": 1},
			}, []string{"source", "path"}, false),
			FileFields:       proto.FileFieldDecl{Input: []string{"source"}},
			AuditPlainFields: []string{"if_exists", "expected_version"},
		},
		{
			Name: "wait", Capability: Capability,
			Description: "等待目录中匹配且大小稳定的新普通文件，返回全部候选；不推断文件归属。",
			InputSchema: proto.ObjectSchema(map[string]any{
				"dir":             map[string]any{"type": "string", "minLength": 1},
				"glob":            map[string]any{"type": "string"},
				"after_cursor":    map[string]any{"type": "string"},
				"stable_ms":       map[string]any{"type": "integer", "minimum": 0},
				"timeout_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 600},
			}, []string{"dir"}, false),
			AuditPlainFields: []string{"stable_ms", "timeout_seconds"},
		},
	},
}

// StatParams 是 stat 的调用方参数。
type StatParams struct {
	Path string `json:"path"`
}

// StatResult 是 stat 的元信息结果。
type StatResult struct {
	Type         string `json:"type"`
	Size         int64  `json:"size"`
	Mtime        string `json:"mtime"`
	ResolvedPath string `json:"resolved_path"`
	Version      string `json:"version"`
}

// ListParams 是 list 的调用方参数。
type ListParams struct {
	Path   string `json:"path"`
	Glob   string `json:"glob,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// ListEntry 是目录中的一个条目。
type ListEntry struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Size         int64  `json:"size"`
	Mtime        string `json:"mtime"`
	ResolvedPath string `json:"resolved_path"`
	Version      string `json:"version"`
}

// ListResult 是 list 的分页结果。
type ListResult struct {
	Entries    []ListEntry `json:"entries"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

// PullParams 是 pull 的调用方参数。
type PullParams struct {
	Path     string `json:"path"`
	MaxBytes int64  `json:"max_bytes,omitempty"`
}

// PullResult 是 pull 的快照结果；file 是待由节点上传换 ID 的绝对路径。
type PullResult struct {
	File          string `json:"file"`
	Name          string `json:"name"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
	SourceChanged bool   `json:"source_changed"`
}

// PushParams 是 push 的调用方参数。节点会把 source 的 aru-file 引用换成本机路径。
type PushParams struct {
	Source          string `json:"source"`
	Path            string `json:"path"`
	IfExists        string `json:"if_exists,omitempty"`
	ExpectedVersion string `json:"expected_version,omitempty"`
}

// PushResult 是 push 原子写入后的文件结果。
type PushResult struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Version string `json:"version"`
}

// WaitParams 是 wait 的调用方参数。
type WaitParams struct {
	Dir            string `json:"dir"`
	Glob           string `json:"glob,omitempty"`
	AfterCursor    string `json:"after_cursor,omitempty"`
	StableMS       int64  `json:"stable_ms,omitempty"`
	TimeoutSeconds int64  `json:"timeout_seconds,omitempty"`
}

// WaitCandidate 是一个大小和修改时间已连续稳定的普通文件。
type WaitCandidate struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Mtime   string `json:"mtime"`
	Version string `json:"version"`
}

// WaitResult 是 wait 的结果。超时时 Candidates 为空，并携带最新游标。
type WaitResult struct {
	Candidates []WaitCandidate `json:"candidates"`
	Cursor     string          `json:"cursor"`
}

// Internal 是节点注入的执行信封；Params 保持调用方 JSON 原样，不可信的
// 调用方内容不能直接设置租约目录、数据目录或路径根。
type Internal struct {
	Params     json.RawMessage `json:"params"`
	LeaseDir   string          `json:"lease_dir"`
	LeaseID    string          `json:"lease_id"`
	DispatchID string          `json:"dispatch_id"`
	DataDir    string          `json:"data_dir"`
	Roots      []string        `json:"roots,omitempty"`
}
