package client

import (
	"time"
)

func init() {
	Register(Op{
		Name:    "status",
		Use:     "status",
		Summary: "Show gateway, device, and lease status.",
		Params: []Param{
			{Name: "json", Flag: "json", Schema: "bool", Help: "force JSON output even on a terminal"},
			{Name: "watch", Flag: "watch", Schema: "bool", Help: "terminal only: clear and redraw every 2s until Ctrl-C"},
		},
		Run: func(env *Env, got map[string]string) error {
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			fetch := func() (map[string]any, error) {
				var out map[string]any
				if err := c.Do("GET", "/v1/status", nil, &out); err != nil {
					return nil, err
				}
				return out, nil
			}
			// 管道/MCP 走 JSON：MCP 的 env.StdoutTTY 恒为 false（RunCLI 判定），
			// --json 在终端下强制 JSON，优先于 --watch。
			if got["json"] == "1" || !env.StdoutTTY {
				out, err := fetch()
				if err != nil {
					return err
				}
				return printJSON(env, out)
			}
			if got["watch"] == "1" {
				ticker := time.NewTicker(statusWatchInterval)
				defer ticker.Stop()
				return runStatusWatch(env.Stdout, fetch, ticker.C, time.Now)
			}
			out, err := fetch()
			if err != nil {
				return err
			}
			return renderStatusTable(env.Stdout, out, time.Now())
		},
	})
}
