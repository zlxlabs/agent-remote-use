package proto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

// DeclDigest 计算适配器声明的确定性摘要：SHA-256，64 位小写 hex。
// 序列化前做顺序无关规范化：Actions 按 Name 排序副本，AuditPlainFields 与
// FileFields.Input/MixedInput/Output 排序副本；InputSchema 的 map 由 encoding/json 按
// key 字典序输出。声明任何字段（含 Capability/Abortable）变化都会改变摘要。
// 节点在 hello 里按资源上报本地声明的摘要，网关与各自编译期内置声明比对，
// 检测同名适配器的声明漂移；网关只核对摘要，不接受节点上传声明。
func DeclDigest(d AdapterDecl) string {
	norm := d
	norm.Actions = append([]ActionDecl(nil), d.Actions...)
	sort.Slice(norm.Actions, func(i, j int) bool { return norm.Actions[i].Name < norm.Actions[j].Name })
	for i := range norm.Actions {
		norm.Actions[i].AuditPlainFields = sortedStrings(norm.Actions[i].AuditPlainFields)
		norm.Actions[i].FileFields.Input = sortedStrings(norm.Actions[i].FileFields.Input)
		norm.Actions[i].FileFields.MixedInput = sortedStrings(norm.Actions[i].FileFields.MixedInput)
		norm.Actions[i].FileFields.Output = sortedStrings(norm.Actions[i].FileFields.Output)
	}
	b, err := json.Marshal(norm)
	if err != nil {
		// 声明是编译期内置纯数据；序列化失败属于程序错误，fail fast。
		panic(fmt.Sprintf("decl digest: marshal AdapterDecl %s: %v", d.Name, err))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}
