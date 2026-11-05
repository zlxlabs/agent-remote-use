package client

import (
	"encoding/json"

	"github.com/zlxlabs/agent-remote-use/proto"
)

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
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/calls", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
