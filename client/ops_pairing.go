package client

import (
	"strconv"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	Register(Op{
		Name:    "admin.pairing.create",
		Use:     "admin pairing create",
		Summary: "Create a pairing invitation for a device to join.",
		Params: []Param{
			{Name: "grant_token_id", Flag: "grant-token-id", Required: true, Schema: "string", Help: "agent token id that will receive the device grants"},
			{Name: "ttl_seconds", Flag: "ttl-seconds", Schema: "string", Help: "redeem deadline in seconds, default 600"},
			{Name: "replace_device", Flag: "replace-device", Schema: "string", Help: "explicitly replace credentials for an existing device"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"grant_token_id": args["grant_token_id"]}
			if args["replace_device"] != "" {
				body["replace_device"] = args["replace_device"]
			}
			if args["ttl_seconds"] != "" {
				n, err := strconv.Atoi(args["ttl_seconds"])
				if err != nil {
					return proto.NewError(proto.BAD_REQUEST, "ttl-seconds must be an integer")
				}
				body["ttl_seconds"] = n
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/pairings", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.pairing.list",
		Use:     "admin pairing list",
		Summary: "List pending and approved pairings.",
		Run: func(env *Env, _ map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("GET", "/v1/admin/pairings", nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.pairing.approve",
		Use:     "admin pairing approve",
		Summary: "Approve a pending pairing and grant selected resources.",
		Params: []Param{
			{Name: "pairing_id", Flag: "pairing-id", Required: true, Schema: "string", Help: "pairing id"},
			{Name: "resources", Flag: "resources", Schema: "string", Help: "approved resources, comma-separated (subset of offered, no exec); empty only for replacement"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			body := map[string]any{
				"pairing_id": args["pairing_id"],
				"resources":  splitList(args["resources"]),
			}
			if err := c.Do("POST", "/v1/admin/pairings/approve", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "admin.pairing.reject",
		Use:     "admin pairing reject",
		Summary: "Reject a pairing.",
		Params: []Param{
			{Name: "pairing_id", Flag: "pairing-id", Required: true, Schema: "string", Help: "pairing id"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/admin/pairings/reject", map[string]string{"pairing_id": args["pairing_id"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
