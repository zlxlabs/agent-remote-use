package client

func init() {
	Register(Op{
		Name:    "status",
		Use:     "status",
		Summary: "Show gateway, device, and lease status.",
		Run: func(env *Env, _ map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("GET", "/v1/status", nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
