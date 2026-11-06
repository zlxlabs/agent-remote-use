package client

import (
	"net/http"
	"net/url"
)

func init() {
	Register(Op{
		Name: "device.tools",
		Use:  "device tools",
		Params: []Param{
			{Name: "device", Flag: "device", Required: true, Schema: "string"},
			{Name: "resource", Flag: "resource", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			q := url.Values{}
			q.Set("device", args["device"])
			q.Set("resource", args["resource"])
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do(http.MethodGet, "/v1/tools?"+q.Encode(), nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
