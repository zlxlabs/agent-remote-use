package node

import (
	"encoding/json"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type finishStage struct{}

func (finishStage) name() string { return "finish" }

// finish 把结果里声明的输出路径产物回传网关，路径换成文件 ID。
// 工具已成功但回传失败时返回 PARTIAL：保留工具结果、未送达字段置空并列入
// missing，绝不把调用记成失败。
func (finishStage) run(env *callEnv) error {
	if len(env.Result) == 0 || string(env.Result) == "null" {
		return nil
	}
	inv, ok := env.n.invoker(env.Resource)
	if !ok {
		return nil
	}
	fields, ok := fileFieldsOf(inv, env.Resource, env.Tool)
	if !ok || len(fields.Output) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(env.Result, &m); err != nil {
		return nil
	}
	var missing []string
	changed := false
	for _, field := range fields.Output {
		raw, ok := m[field]
		if !ok || string(raw) == "null" {
			continue
		}
		var p string
		if err := json.Unmarshal(raw, &p); err != nil || p == "" {
			continue
		}
		fileID, err := env.n.uploadArtifact(env, p)
		if err != nil {
			proto.Log(env.CallID, env.LeaseID, env.Device, "artifact upload failed: "+err.Error())
			m[field] = json.RawMessage("null")
			missing = append(missing, field)
			changed = true
			continue
		}
		b, err := json.Marshal(fileID)
		if err != nil {
			return err
		}
		m[field] = b
		changed = true
	}
	if !changed {
		return nil
	}
	nb, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return &partialError{Result: nb, Missing: missing}
	}
	env.Result = nb
	return nil
}
