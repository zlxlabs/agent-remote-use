package client

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// callHTTPTimeout 要大于网关服务端调用超时（默认 60 秒）：断线时网关在
// 服务端超时后返回 RESULT_UNKNOWN，客户端不能先到时。
const callHTTPTimeout = 90 * time.Second

func init() {
	Register(Op{
		Name: "call",
		Use:  "call",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
			{Name: "resource", Flag: "resource", Required: true, Schema: "string"},
			{Name: "tool", Flag: "tool", Required: true, Schema: "string"},
			{Name: "params", Flag: "params", Required: true, Schema: "json"},
			{Name: "call_id", Flag: "call-id", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			callID := args["call_id"]
			if callID == "" {
				id, err := proto.NewID("c_")
				if err != nil {
					return err
				}
				callID = id
			}
			body := map[string]any{
				"call_id":  callID,
				"lease_id": args["lease"],
				"resource": args["resource"],
				"tool":     args["tool"],
				"params":   json.RawMessage(args["params"]),
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, HTTP: &http.Client{Timeout: callHTTPTimeout}}
			if err := c.Do("POST", "/v1/calls", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "call result",
		Use:  "call result",
		Params: []Param{
			{Name: "id", Flag: "id", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, HTTP: &http.Client{Timeout: callHTTPTimeout}}
			if err := c.Do("GET", "/v1/calls/"+args["id"], nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
