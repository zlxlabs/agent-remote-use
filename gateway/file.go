package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// authorizeHistory applies the same lease-wide authorization to evidence and downloads.
// The caller holds g.mu so removal cannot race the snapshot check.
func (g *Gateway) authorizeHistory(id *identity, l *lease.Lease) (bool, error) {
	var removed string
	var authorized int
	if err := g.db.QueryRow(`SELECT removed_device_id, removed_holder_authorized FROM leases WHERE id = ?`, l.ID).Scan(&removed, &authorized); err != nil {
		return false, err
	}
	if id.kind == proto.KindAdmin {
		return removed != "", nil
	}
	if removed != "" {
		if id.tokenID != l.HolderTokenID || authorized == 0 {
			return true, proto.NewError(proto.UNAUTHORIZED, "removed device history not authorized")
		}
		return true, nil
	}
	owner, err := g.tokenUser(l.HolderTokenID)
	if err != nil {
		return false, err
	}
	if owner != id.user {
		return false, proto.NewError(proto.UNAUTHORIZED, "lease belongs to another user")
	}
	for _, rh := range l.Resources {
		allowed, err := g.hasResourceGrant(id.tokenID, l.Device, rh.Name)
		if err != nil {
			return false, err
		}
		if !allowed {
			return false, proto.NewError(proto.UNAUTHORIZED, "lease resource is not in token whitelist")
		}
	}
	return false, nil
}

// fileResourceGranted 判断令牌对文件绑定资源是否有精确白名单；管理员由调用方先判。
func (g *Gateway) fileResourceGranted(tokenID string, f *fileRow) (bool, error) {
	if f.Resource == "" {
		return false, nil
	}
	return g.hasResourceGrant(tokenID, f.Device, f.Resource)
}

// fileFields 通过设备和资源对应的声明取动作文件字段。
func (g *Gateway) fileFields(device, resource, tool string) (proto.FileFieldDecl, bool) {
	decl, ok := g.declarationFor(device, resource)
	if !ok {
		return proto.FileFieldDecl{}, false
	}
	for _, action := range decl.Actions {
		if action.Name == tool {
			return action.FileFields, true
		}
	}
	return proto.FileFieldDecl{}, false
}

// checkFileRefs 在下发前预检 params 里的文件引用，不通过则调用不下发：
// 输入字段只接受 aru-file: 占位符，字面路径 INVALID_FILE_REF；
// 引用的文件不得过期，且归属调用者 User 并有资源白名单权限，管理员除外；
// 输出字段由节点填路径，Agent 传值拒绝。
func (g *Gateway) checkFileRefs(id *identity, device, resource, tool string, params json.RawMessage) error {
	fields, ok := g.fileFields(device, resource, tool)
	if !ok || (len(fields.Input) == 0 && len(fields.MixedInput) == 0 && len(fields.Output) == 0) {
		return nil
	}
	if len(params) == 0 || string(params) == "null" {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(params))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return nil
	}
	m := make(map[string]json.RawMessage)
	var keys []string
	declared := append(append(append([]string{}, fields.Input...), fields.MixedInput...), fields.Output...)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return proto.NewError(proto.BAD_REQUEST, "invalid params object")
		}
		key, ok := token.(string)
		if !ok {
			return proto.NewError(proto.BAD_REQUEST, "invalid params object")
		}
		for _, field := range declared {
			if key != field && strings.EqualFold(key, field) {
				return proto.NewError(proto.BAD_REQUEST, "file field must be named "+field)
			}
		}
		for _, previous := range keys {
			if strings.EqualFold(key, previous) {
				return proto.NewError(proto.BAD_REQUEST, "duplicate parameter key")
			}
		}
		keys = append(keys, key)
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "invalid params object")
		}
		m[key] = raw
	}
	if _, err := decoder.Token(); err != nil {
		return proto.NewError(proto.BAD_REQUEST, "invalid params object")
	}
	for _, field := range fields.Output {
		if raw, ok := m[field]; ok && string(raw) != "null" && string(raw) != `""` {
			return proto.NewError(proto.INVALID_FILE_REF, "output field "+field+" is filled by node")
		}
	}
	var fileIDs []string
	for _, field := range fields.Input {
		raw, ok := m[field]
		if !ok || string(raw) == "null" {
			continue
		}
		refs, valid := proto.ParseFileRefs(raw)
		if !valid {
			return proto.NewError(proto.INVALID_FILE_REF, "input field "+field+" only accepts "+proto.FileRefPrefix+"<id>")
		}
		fileIDs = append(fileIDs, refs.IDs...)
	}
	for _, field := range fields.MixedInput {
		var values []string
		if err := json.Unmarshal(m[field], &values); err != nil {
			continue // 节点解码非字符串数组时会报错。
		}
		for _, value := range values {
			if fileID, ok := proto.ParseFileRef(value); ok {
				fileIDs = append(fileIDs, fileID)
			}
		}
	}
	for _, fileID := range fileIDs {
		f, err := g.getFile(fileID)
		if err != nil {
			return err
		}
		if f.ExpireAt <= g.clock.Now().Unix() {
			return proto.NewError(proto.NOT_FOUND, "file expired")
		}
		if id.kind == proto.KindAdmin {
			continue
		}
		if f.UserID != id.user {
			return proto.NewError(proto.UNAUTHORIZED, "file belongs to another user")
		}
		allowed, err := g.fileResourceGranted(id.tokenID, f)
		if err != nil {
			return err
		}
		if !allowed {
			return proto.NewError(proto.UNAUTHORIZED, "file resource is not in token whitelist")
		}
	}
	return nil
}

// expandCallResult 把调用结果里的 {"result_file":"<id>"} 引用展开成文件内容，
// 供调用响应的唯一投影 projectCallResponse 使用（首次响应、重复提交、call
// result、cancel 幂等返回同一出口）。引用只在文件是节点为本次调用上传的结果
// 文件时生效：/v1/node/results?call_id= 上传时把调用行写入 files.call_id，
// kind=result、call_id 绑定本调用、user 同为调用者（同 call_id 可被同设备上
// 不同令牌使用，user 是绑定校验的一部分，不是旧「同 User 即展开」的近似判断）。
// 上游输出可以构造任意引用，绑定是唯一可信证据；不满足绑定的引用是普通结果，
// 原样返回、不读文件。超过 WS 单条上限不整读：返回引用并由响应顶层标
// result_file 与 too_large。文件行/内容丢失或读失败不改写调用状态：返回引用
// 并由响应顶层标 result_error（错误码字面量）。DB 故障仍上抛。
func (g *Gateway) expandCallResult(c *callRow, user string, raw json.RawMessage) (json.RawMessage, string, string, error) {
	var ref struct {
		ResultFile string `json:"result_file"`
	}
	if err := json.Unmarshal(raw, &ref); err != nil || ref.ResultFile == "" {
		return raw, "", "", nil
	}
	f, err := g.getFile(ref.ResultFile)
	if err != nil {
		if pe, ok := err.(*proto.Error); ok && pe.Code == proto.NOT_FOUND {
			return raw, ref.ResultFile, proto.NOT_FOUND, nil
		}
		return nil, "", "", err
	}
	if f.Kind != "result" || f.CallID != c.CallID || f.UserID != user {
		return raw, "", "", nil
	}
	if f.Size > proto.MaxWSMessage {
		return raw, ref.ResultFile, "too_large", nil
	}
	file, err := g.openFileContent(f.ID)
	if err != nil {
		if os.IsNotExist(err) {
			return raw, ref.ResultFile, proto.NOT_FOUND, nil
		}
		return raw, ref.ResultFile, proto.INTERNAL, nil
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, proto.MaxWSMessage+1))
	if err != nil {
		return raw, ref.ResultFile, proto.INTERNAL, nil
	}
	if len(data) > proto.MaxWSMessage {
		// 行上 size 与实际内容不一致时以实际为准：超限不展开。
		return raw, ref.ResultFile, "too_large", nil
	}
	return json.RawMessage(data), "", "", nil
}
