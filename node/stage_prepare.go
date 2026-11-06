package node

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/adapter/ego"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type prepareStage struct{}

func (prepareStage) name() string { return "prepare" }

// prepare 处理适配器声明文件字段后的参数替换：
// 输入字段只接受 aru-file: 占位符（字面路径 INVALID_FILE_REF），占位符换成
// 租约目录内的绝对路径；文件拉取或校验失败时调用不下发上游。
// 输出字段由节点填入租约目录路径：Agent 传非空值拒绝；显式传空串或 null
// 表示请求产物输出；不传则本次调用不涉及产物。
// 返回前复核租约：拉取期间回收已开始时，上游不会被启动。
func (prepareStage) run(env *callEnv) error {
	inv, ok := env.n.invoker(env.Resource)
	if !ok {
		return proto.NewError(proto.BAD_REQUEST, "no adapter for resource")
	}
	fields, ok := fileFieldsOf(inv, env.Resource, env.Tool)
	if !ok || (len(fields.Input) == 0 && len(fields.Output) == 0) {
		return nil
	}
	var egoCall *ego.Internal
	params := env.Params
	if declarer, ok := inv.(declSource); ok && declarer.Decl().Name == "ego" {
		var internal ego.Internal
		if err := json.Unmarshal(env.Params, &internal); err != nil || internal.LeaseID == "" || internal.DispatchID == "" {
			return proto.NewError(proto.BAD_REQUEST, "ego call context is invalid")
		}
		egoCall = &internal
		params = internal.Params
	}
	m := map[string]json.RawMessage{}
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &m); err != nil || m == nil {
			return proto.NewError(proto.BAD_REQUEST, "params must be a JSON object when the action declares file fields")
		}
	}
	replaced := false
	var outDir string
	// 先做违规检查再拉取：参数本身不合法时，不执行有副作用的下载
	for _, field := range fields.Output {
		raw, ok := m[field]
		if !ok {
			continue // 未请求产物输出
		}
		if string(raw) != "null" && string(raw) != `""` {
			return proto.NewError(proto.INVALID_FILE_REF, "output field "+field+" is filled by node")
		}
	}
	for _, field := range fields.Input {
		raw, ok := m[field]
		if !ok || string(raw) == "null" {
			continue
		}
		refs, valid := proto.ParseFileRefs(raw)
		if !valid {
			return proto.NewError(proto.INVALID_FILE_REF, "input field "+field+" only accepts "+proto.FileRefPrefix+"<id>")
		}
		paths := make([]string, 0, len(refs.IDs))
		for _, fileID := range refs.IDs {
			path, err := env.n.fetchInputFile(env, fileID)
			if err != nil {
				return err
			}
			paths = append(paths, path)
		}
		var value any = paths
		if !refs.Array {
			value = paths[0]
		}
		b, err := json.Marshal(value)
		if err != nil {
			return err
		}
		m[field] = b
		replaced = true
	}
	for _, field := range fields.Output {
		raw, ok := m[field]
		if !ok {
			continue // 未请求产物输出
		}
		if string(raw) != "null" && string(raw) != `""` {
			return proto.NewError(proto.INVALID_FILE_REF, "output field "+field+" is filled by node")
		}
		if outDir == "" {
			if env.n.cfg.DataDir == "" {
				return proto.NewError(proto.BAD_REQUEST, "node data-dir required for file calls")
			}
			outDir = filepath.Join(env.n.leaseDir(env.LeaseID), "out")
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				return proto.NewError(proto.INTERNAL, "out dir: "+err.Error())
			}
		}
		b, err := json.Marshal(filepath.Join(outDir, field))
		if err != nil {
			return err
		}
		m[field] = b
		replaced = true
	}
	if !replaced {
		if egoCall == nil {
			return nil
		}
	}
	nb, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if egoCall != nil {
		egoCall.Params = nb
		env.Params, err = json.Marshal(egoCall)
		if err != nil {
			return err
		}
	} else {
		env.Params = nb
	}
	// 启动上游前复核：拉取文件期间租约可能已被回收（反例 25）
	if _, ok := env.n.lookupLease(env.LeaseID); !ok {
		return proto.NewError(proto.LEASE_EXPIRED, "lease released before invoke")
	}
	return nil
}
