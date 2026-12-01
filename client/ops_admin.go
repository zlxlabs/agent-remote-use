package client

import "net/url"

func init() {
	Register(Op{
		Name:    "admin.alert.test",
		Use:     "admin alert test",
		Summary: "Send a test message to the configured alert webhook.",
		Run: func(env *Env, _ map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/alert/test", nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	registerAdminDeviceToggle("disable")
	registerAdminDeviceToggle("enable")
	Register(Op{
		Name:    "admin.token.create",
		Use:     "admin token create",
		Summary: "Create an agent or node token.",
		Params: []Param{
			{Name: "kind", Flag: "kind", Required: true, Schema: "string", Help: "token kind, for example agent"},
			{Name: "user", Flag: "user", Schema: "string", Help: "token owner name"},
			{Name: "resources", Flag: "resources", Schema: "string", Help: "granted resources, comma-separated device:resource"},
			{Name: "capabilities", Flag: "capabilities", Schema: "string", Help: "optional capability grants, comma-separated"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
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
		Name:    "admin.token.list",
		Use:     "admin token list",
		Summary: "List tokens.",
		Run: func(env *Env, _ map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("GET", "/v1/admin/tokens", nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.token.grant",
		Use:     "admin token grant",
		Summary: "Append exact device:resource grants to an existing agent token.",
		Params: []Param{
			{Name: "id", Flag: "id", Required: true, Schema: "string", Help: "agent token id"},
			{Name: "resources", Flag: "resources", Required: true, Schema: "string", Help: "exact grants, comma-separated device:resource (no wildcards)"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			body := map[string]any{
				"token_id":  args["id"],
				"resources": splitList(args["resources"]),
			}
			if err := c.Do("POST", "/v1/admin/tokens/grant", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.token.revoke",
		Use:     "admin token revoke",
		Summary: "Revoke a token by id.",
		Params: []Param{
			{Name: "id", Flag: "id", Required: true, Schema: "string", Help: "token id"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/tokens/revoke", map[string]string{"id": args["id"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.device.add",
		Use:     "admin device add",
		Summary: "Register a device and print its node token.",
		Params: []Param{
			{Name: "name", Flag: "name", Required: true, Schema: "string", Help: "device name"},
			{Name: "platform", Flag: "platform", Schema: "string", Help: "device platform, for example darwin"},
			{Name: "tag", Flag: "tag", Schema: "string", Help: "device tags, comma-separated"},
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
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/devices", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.lease.revoke",
		Use:     "admin lease revoke",
		Summary: "Force-revoke a lease by id.",
		Params: []Param{
			{Name: "id", Flag: "id", Required: true, Schema: "string", Help: "lease id"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/leases/revoke", map[string]string{"lease_id": args["id"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.device.remove",
		Use:     "admin device remove",
		Summary: "Remove a device, revoke its node token, and delete its grants.",
		Params: []Param{
			{Name: "name", Flag: "name", Required: true, Schema: "string", Help: "device name"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/devices/remove", map[string]string{"name": args["name"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.device.retoken",
		Use:     "admin device retoken",
		Summary: "Rotate a device node token.",
		Params: []Param{
			{Name: "name", Flag: "name", Required: true, Schema: "string", Help: "device name"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/devices/retoken", map[string]string{"name": args["name"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.audit.list",
		Use:     "admin audit list",
		Summary: "List redacted call audit records (since is Unix seconds).",
		Params: []Param{
			{Name: "device", Flag: "device", Schema: "string", Help: "exact device name"},
			{Name: "since", Flag: "since", Schema: "string", Help: "include calls at or after this Unix timestamp in seconds"},
			{Name: "limit", Flag: "limit", Schema: "string", Help: "maximum records (default 50, maximum 500)"},
		},
		Run: func(env *Env, args map[string]string) error {
			query := url.Values{}
			for _, name := range []string{"device", "since", "limit"} {
				if args[name] != "" {
					query.Set(name, args[name])
				}
			}
			path := "/v1/admin/calls"
			if encoded := query.Encode(); encoded != "" {
				path += "?" + encoded
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("GET", path, nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.device.clear",
		Use:     "admin device clear",
		Summary: "Clear unavailable resource state and ask the node to recheck quarantined resources.",
		Params: []Param{
			{Name: "name", Flag: "name", Schema: "string", Help: "device name"},
			{Name: "all", Flag: "all", Schema: "bool", Help: "clear every device"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"name": args["name"]}
			if args["all"] != "" {
				body["all"] = true
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/devices/clear", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}

func registerAdminDeviceToggle(action string) {
	summary := "Disable a device so it cannot take leases."
	if action == "enable" {
		summary = "Enable a previously disabled device."
	}
	Register(Op{
		Name:    "admin.device." + action,
		Use:     "admin device " + action,
		Summary: summary,
		Params: []Param{
			{Name: "name", Flag: "name", Schema: "string", Help: "device name"},
			{Name: "all", Flag: "all", Schema: "bool", Help: "apply to every device"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"name": args["name"]}
			if args["all"] != "" {
				body["all"] = true
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/devices/"+action, body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
