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

func Declaration() proto.AdapterDecl { return echodecl.Declaration }

func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	if tool != echodecl.Declaration.Actions[0].Name {
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown echo tool")
	}
	a.Invokes.Add(1)
	a.LastTool = tool
	a.LastParams = append([]byte(nil), params...)
	if a.LogPath != "" {
		var rec bytes.Buffer
		rec.WriteString(`{"tool":`)
		tb, err := json.Marshal(tool)
		if err != nil {
			return nil, err
		}
		rec.Write(tb)
		rec.WriteString(`,"params":`)
		if len(params) == 0 {
			rec.WriteString("null")
		} else {
			rec.Write(params)
		}
		rec.WriteByte('}')
		rec.WriteByte('\n')
		f, err := os.OpenFile(a.LogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(rec.Bytes())
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	var out bytes.Buffer
	out.WriteString(`{"tool":`)
	tb, err := json.Marshal(tool)
	if err != nil {
		return nil, err
	}
	out.Write(tb)
	out.WriteString(`,"params":`)
	if len(params) == 0 {
		out.WriteString("null")
	} else {
		out.Write(params)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}
