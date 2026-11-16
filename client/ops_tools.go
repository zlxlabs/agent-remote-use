package client

import (
	"net/http"
	"net/url"
)

func init() {
	Register(Op{
		Name:    "device.tools",
		Use:     "device tools",
		Summary: "List tools declared by a device resource.",
		Params: []Param{
			{Name: "device", Flag: "device", Required: true, Schema: "string", Help: "device name"},
			{Name: "resource", Flag: "resource", Required: true, Schema: "string", Help: "resource name, for example echo"},
		},
		Run: func(env *Env, args map[string]string) error {
			q := url.Values{}
			q.Set("device", args["device"])
			q.Set("resource", args["resource"])
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do(http.MethodGet, "/v1/tools?"+q.Encode(), nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
