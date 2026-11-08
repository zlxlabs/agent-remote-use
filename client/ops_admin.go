package client

func init() {
	registerAdminDeviceToggle("disable")
	registerAdminDeviceToggle("enable")
	Register(Op{
		Name: "admin.token.create",
		Use:  "admin token create",
		Params: []Param{
			{Name: "kind", Flag: "kind", Required: true, Schema: "string"},
			{Name: "user", Flag: "user", Schema: "string"},
			{Name: "resources", Flag: "resources", Schema: "string"},
			{Name: "capabilities", Flag: "capabilities", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			body := map[string]string{
				"kind":      args["kind"],
				"user":      args["user"],
				"resources": args["resources"],
			}
			if args["capabilities"] != "" {
				body["capabilities"] = args["capabilities"]
			}
			if err := c.Do("POST", "/v1/admin/tokens", body, &out); err != nil {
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
			{Name: "platform", Flag: "platform", Schema: "string"},
			{Name: "tag", Flag: "tag", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"name": args["name"]}
			if args["platform"] != "" {
				body["platform"] = args["platform"]
			}
			if tags := splitList(args["tag"]); len(tags) > 0 {
				body["tags"] = tags
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/admin/devices", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "admin.lease.revoke",
		Use:  "admin lease revoke",
		Params: []Param{
			{Name: "id", Flag: "id", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/admin/leases/revoke", map[string]string{"lease_id": args["id"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "admin.device.retoken",
		Use:  "admin device retoken",
		Params: []Param{
			{Name: "name", Flag: "name", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/admin/devices/retoken", map[string]string{"name": args["name"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "admin.device.clear",
		Use:  "admin device clear",
		Params: []Param{
			{Name: "name", Flag: "name", Schema: "string"},
			{Name: "all", Flag: "all", Schema: "bool"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"name": args["name"]}
			if args["all"] != "" {
				body["all"] = true
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/admin/devices/clear", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}

func registerAdminDeviceToggle(action string) {
	Register(Op{
		Name: "admin.device." + action,
		Use:  "admin device " + action,
		Params: []Param{
			{Name: "name", Flag: "name", Schema: "string"},
			{Name: "all", Flag: "all", Schema: "bool"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"name": args["name"]}
			if args["all"] != "" {
				body["all"] = true
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/admin/devices/"+action, body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
