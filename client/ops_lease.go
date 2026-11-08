package client

import (
	"net/http"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// noTimeoutClient 用于 --wait 排队长连接：排队上限由服务端与旗标约束，
// 不受默认 60 秒客户端超时影响。
func noTimeoutClient() *http.Client { return &http.Client{} }

func parseDurationFlag(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, proto.NewError(proto.BAD_REQUEST, "invalid duration "+s)
	}
	return d, nil
}

func init() {
	Register(Op{
		Name: "lease.acquire",
		Use:  "lease acquire",
		Params: []Param{
			{Name: "device", Flag: "device", Schema: "string"},
			{Name: "platform", Flag: "platform", Schema: "string"},
			{Name: "tag", Flag: "tag", Schema: "string"},
			{Name: "desktop", Flag: "desktop", Schema: "bool"},
			{Name: "browser", Flag: "browser", Schema: "string"},
			{Name: "resource", Flag: "resource", Schema: "string"},
			{Name: "ttl", Flag: "ttl", Schema: "string"},
			{Name: "wait", Flag: "wait", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			// 设备选择器：设备名、平台或标签三选一。
			if args["device"] == "" && args["platform"] == "" && args["tag"] == "" {
				return proto.NewError(proto.BAD_REQUEST, "one of --device, --platform, --tag required")
			}
			if args["device"] != "" && (args["platform"] != "" || args["tag"] != "") {
				return proto.NewError(proto.BAD_REQUEST, "--device cannot be combined with --platform or --tag")
			}
			resources := []string{}
			if args["desktop"] != "" {
				resources = append(resources, lease.ResourceDesktop)
			}
			for _, p := range splitList(args["browser"]) {
				backend, profile, found := strings.Cut(p, ":")
				if !found || backend == "" || profile == "" || strings.HasPrefix(p, "browser:") {
					return proto.NewError(proto.BAD_REQUEST, "browser shorthand must include backend, for example webbridge:work or ego:work#2")
				}
				resources = append(resources, "browser:"+p)
			}
			resources = append(resources, splitList(args["resource"])...)
			if len(resources) == 0 {
				return proto.NewError(proto.BAD_REQUEST, "at least one of --desktop, --browser, --resource required")
			}
			ttl, err := parseDurationFlag(args["ttl"])
			if err != nil {
				return err
			}
			wait, err := parseDurationFlag(args["wait"])
			if err != nil {
				return err
			}
			body := map[string]any{"resources": resources}
			if args["device"] != "" {
				body["device"] = args["device"]
			}
			if args["platform"] != "" {
				body["platform"] = args["platform"]
			}
			if tags := splitList(args["tag"]); len(tags) > 0 {
				body["tags"] = tags
			}
			if ttl > 0 {
				body["ttl_seconds"] = int64(ttl / time.Second)
			}
			if wait > 0 {
				body["wait_seconds"] = int64(wait / time.Second)
			}
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if wait > 0 {
				// 排队是长连接，不受默认 60 秒客户端超时影响。
				c.HTTP = noTimeoutClient()
			}
			var out map[string]any
			if err := c.Do("POST", "/v1/leases", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "lease.renew",
		Use:  "lease renew",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
			{Name: "ttl", Flag: "ttl", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"lease_id": args["lease"]}
			ttl, err := parseDurationFlag(args["ttl"])
			if err != nil {
				return err
			}
			if ttl > 0 {
				body["ttl_seconds"] = int64(ttl / time.Second)
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/leases/renew", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name: "lease.extend",
		Use:  "lease extend",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
			{Name: "add", Flag: "add", Schema: "string"},
			{Name: "ttl", Flag: "ttl", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"lease_id": args["lease"]}
			adds := splitList(args["add"])
			ttl, err := parseDurationFlag(args["ttl"])
			if err != nil {
				return err
			}
			if len(adds) > 0 {
				body["add_resources"] = adds
			}
			if ttl > 0 {
				body["ttl_seconds"] = int64(ttl / time.Second)
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/leases/extend", body, &out); err != nil {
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
			{Name: "resource", Flag: "resource", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"lease_id": args["lease"]}
			if args["resource"] != "" {
				body["resource"] = args["resource"]
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			if err := c.Do("POST", "/v1/leases/release", body, &out); err != nil {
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
