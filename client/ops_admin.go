package client

func init() {
	Register(Op{
		Name: "admin.token.create",
		Use:  "admin token create",
		Params: []Param{
			{Name: "kind", Flag: "kind", Required: true, Schema: "string"},
			{Name: "user", Flag: "user", Schema: "string"},
			{Name: "resources", Flag: "resources", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/admin/tokens", map[string]string{
				"kind":      args["kind"],
				"user":      args["user"],
				"resources": args["resources"],
			}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "admin.token.list",
		Use:  "admin token list",
		Run: func(env *Env, _ map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("GET", "/v1/admin/tokens", nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "admin.token.revoke",
		Use:  "admin token revoke",
		Params: []Param{
			{Name: "id", Flag: "id", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/admin/tokens/revoke", map[string]string{"id": args["id"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "admin.device.add",
		Use:  "admin device add",
		Params: []Param{
			{Name: "name", Flag: "name", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/admin/devices", map[string]string{"name": args["name"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
