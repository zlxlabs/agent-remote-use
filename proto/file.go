package proto

import (
	"encoding/json"
	"strings"
	"time"
)

// 文件占位符前缀。适配器声明的输入字段只接受 aru-file:<id>，字面路径拒绝。
const FileRefPrefix = "aru-file:"

// 文件通道专用错误码；其余错误码见 errors.go。
const (
	STORAGE_FULL       = "STORAGE_FULL"
	FILE_HASH_MISMATCH = "FILE_HASH_MISMATCH"
)

// 文件通道时限与保留期。
const (
	FileFetchTimeout     = 10 * time.Minute   // 节点拉取单独限时，不计入调用超时
	TempFileRetention    = 24 * time.Hour     // 上传的临时文件保留期
	ArtifactRetention    = 7 * 24 * time.Hour // 租约产物与结果文件保留期
	StorageCleanupPeriod = time.Hour          // 网关过期清理周期
	DefaultStorageLimit  = 20 << 30           // 存储上限默认 20 GiB
	ResultFileThreshold  = 64 << 10           // 超过 64 KiB 的调用结果落文件存储
)

// FileFieldDecl 声明一个动作的文件字段，是适配器声明数据的一部分，网关和节点都用：
// Input 里的参数接受单个 aru-file: 占位符或非空占位符数组（字面路径 INVALID_FILE_REF）；
// MixedInput 里的字符串数组可混合普通值和文件引用，仅引用接受文件授权检查；
// Output 由节点在调用前填入租约目录路径（Agent 传入时拒绝），执行后回传网关换成文件 ID。
type FileFieldDecl struct {
	Input      []string
	MixedInput []string `json:",omitempty"`
	Output     []string
}

// FilePutResponse 是 file put 与节点产物/结果回传的公共响应。
type FilePutResponse struct {
	FileID     string `json:"file_id"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	Name       string `json:"name"`
	Executable bool   `json:"executable"`
}

// ParseFileRef 校验值是 aru-file:<id> 占位符并返回文件 ID。
// 其他值（含字面路径）返回 ok=false，调用方一律返回 INVALID_FILE_REF。
func ParseFileRef(v string) (string, bool) {
	rest, ok := strings.CutPrefix(v, FileRefPrefix)
	if !ok || rest == "" {
		return "", false
	}
	return rest, true
}

// FileRefInput 保存输入字段引用及其原始形状，供网关校验与节点替换后保形。
type FileRefInput struct {
	IDs   []string
	Array bool
}

// ParseFileRefs 接受单个 aru-file:<id> 或非空的引用字符串数组；不接受字面路径。
func ParseFileRefs(raw json.RawMessage) (FileRefInput, bool) {
	var scalar string
	if json.Unmarshal(raw, &scalar) == nil {
		id, ok := ParseFileRef(scalar)
		if !ok {
			return FileRefInput{}, false
		}
		return FileRefInput{IDs: []string{id}}, true
	}
	var refs []string
	if json.Unmarshal(raw, &refs) != nil || len(refs) == 0 {
		return FileRefInput{}, false
	}
	ids := make([]string, len(refs))
	for i, ref := range refs {
		id, ok := ParseFileRef(ref)
		if !ok {
			return FileRefInput{}, false
		}
		ids[i] = id
	}
	return FileRefInput{IDs: ids, Array: true}, true
}

// ValidFileName 校验文件名：只允许最后一段，不含路径分隔符、Windows 非法字符
// 与控制字符，也不是 Windows 保留名。网关与节点两侧都调用；非法时不做净化。
func ValidFileName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\<>:"|?*`) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	base := name
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return false
	}
	return true
}
