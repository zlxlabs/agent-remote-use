package gateway

import (
	"encoding/json"
	"io"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// fileResourceGranted 判断令牌对文件绑定资源是否有精确白名单；管理员由调用方先判。
func (g *Gateway) fileResourceGranted(tokenID string, f *fileRow) (bool, error) {
	if f.Resource == "" {
		return false, nil
	}
	return g.hasResourceGrant(tokenID, f.Device, f.Resource)
}

// fileFields 取资源+动作的文件字段声明（声明数据来自 declRegistry）。
func (g *Gateway) fileFields(resource, tool string) (proto.FileFieldDecl, bool) {
	for _, d := range g.decls {
		if !declarationResourceMatches(d.Resource, resource) {
			continue
		}
		for _, a := range d.Actions {
			if a.Name == tool {
				return a.FileFields, true
			}
		}
	}
	return proto.FileFieldDecl{}, false
}

// checkFileRefs 在下发前预检 params 里的文件引用，不通过则调用不下发：
// 输入字段只接受 aru-file: 占位符，字面路径 INVALID_FILE_REF；
// 引用的文件不得过期，且归属调用者 User 并有资源白名单权限，管理员除外；
// 输出字段由节点填路径，Agent 传值拒绝。
func (g *Gateway) checkFileRefs(id *identity, resource, tool string, params json.RawMessage) error {
	fields, ok := g.fileFields(resource, tool)
	if !ok || (len(fields.Input) == 0 && len(fields.Output) == 0) {
		return nil
	}
	if len(params) == 0 || string(params) == "null" {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(params, &m); err != nil {
		return nil
	}
	for _, field := range fields.Output {
		if raw, ok := m[field]; ok && string(raw) != "null" && string(raw) != `""` {
			return proto.NewError(proto.INVALID_FILE_REF, "output field "+field+" is filled by node")
		}
	}
	for _, field := range fields.Input {
		raw, ok := m[field]
		if !ok || string(raw) == "null" {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return proto.NewError(proto.INVALID_FILE_REF, "input field "+field+" only accepts "+proto.FileRefPrefix+"<id>")
		}
		fileID, ok := proto.ParseFileRef(s)
		if !ok {
			return proto.NewError(proto.INVALID_FILE_REF, "input field "+field+" only accepts "+proto.FileRefPrefix+"<id>")
		}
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

// expandResultFile 把超限结果的 {"result_file":"<id>"} 引用展开成文件内容。
// 只展开归属同一 User 的文件（call/token/User 一致即可），跨 User 引用原样
// 保留文件 ID 不展开——上游输出可能构造引用读取他人文件；超过 WS 单条上限
// 的文件同样不整读，返回引用。
func (g *Gateway) expandResultFile(r json.RawMessage, user string) (json.RawMessage, error) {
	var ref struct {
		ResultFile string `json:"result_file"`
	}
	if err := json.Unmarshal(r, &ref); err != nil || ref.ResultFile == "" {
		return r, nil
	}
	f, err := g.getFile(ref.ResultFile)
	if err != nil {
		return nil, err
	}
	if f.UserID != user {
		proto.Log("-", "-", "-", "result_file "+ref.ResultFile+" belongs to another user, not expanded")
		return r, nil
	}
	if f.Size > proto.MaxWSMessage {
		return r, nil
	}
	file, err := g.openFileContent(f.ID)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, proto.MaxWSMessage+1))
	if err != nil {
		return nil, err
	}
	if len(data) > proto.MaxWSMessage {
		// 行上 size 与实际内容不一致时以实际为准：超限不展开。
		return r, nil
	}
	return json.RawMessage(data), nil
}
