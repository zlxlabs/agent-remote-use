package echo

import (
	"bytes"
	"encoding/json"
	"os"
	"sync/atomic"

	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type Adapter struct {
	LogPath    string
	Invokes    atomic.Int64
	LastTool   string
	LastParams []byte
}

func (a *Adapter) Decl() proto.AdapterDecl { return echodecl.Declaration }

func (*Adapter) NoSessionCleanupReason() string { return "echo adapter is stateless" }

func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	if tool != echodecl.Declaration.Actions[0].Name {
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown echo tool")
	}
	a.Invokes.Add(1)
	a.LastTool = tool
	a.LastParams = append([]byte(nil), params...)

	// 文件通道：把输入文件的内容写到输出路径（模拟上游产出产物文件）。
	outPath, err := transferFile(params)
	if err != nil {
		return nil, err
	}

	tb, err := json.Marshal(tool)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.WriteString(`{"tool":`)
	out.Write(tb)
	out.WriteString(`,"params":`)
	if len(params) == 0 {
		out.WriteString("null")
	} else {
		out.Write(params)
	}
	if outPath != "" {
		ob, err := json.Marshal(outPath)
		if err != nil {
			return nil, err
		}
		out.WriteString(`,"out_path":`)
		out.Write(ob)
	}
	out.WriteByte('}')
	if a.LogPath != "" {
		f, err := os.OpenFile(a.LogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(append(out.Bytes(), '\n'))
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return out.Bytes(), nil
}

// transferFile 在 params 同时带 path 与 out_path 时把文件内容拷贝过去，
// 返回写入的输出路径；否则返回空串。绝对路径由节点替换占位符后传入。
func transferFile(params []byte) (string, error) {
	var m map[string]json.RawMessage
	if len(params) == 0 || json.Unmarshal(params, &m) != nil {
		return "", nil
	}
	in, out := fieldString(m, "path"), fieldString(m, "out_path")
	if in == "" || out == "" {
		return "", nil
	}
	data, err := os.ReadFile(in)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(out, data, 0o600); err != nil {
		return "", err
	}
	return out, nil
}

func fieldString(m map[string]json.RawMessage, key string) string {
	raw, ok := m[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}
