package client

import "strconv"

func init() {
	Register(Op{
		Name: "lease.acquire",
		Use:  "lease acquire",
		Params: []Param{
			{Name: "device", Flag: "device", Required: true, Schema: "string"},
			{Name: "resource", Flag: "resource", Required: true, Schema: "string"},
			{Name: "ttl", Flag: "ttl-seconds", Schema: "int"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{
				"device":   args["device"],
				"resource": args["resource"],
			}
			if args["ttl"] != "" {
				n, err := strconv.ParseInt(args["ttl"], 10, 64)
				if err != nil {
					return err
				}
				body["ttl_seconds"] = n
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/leases", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "lease.release",
		Use:  "lease release",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/leases/release", map[string]string{"lease_id": args["lease"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "lease.get",
		Use:  "lease get",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("GET", "/v1/leases/"+args["lease"], nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
