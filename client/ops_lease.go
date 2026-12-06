package client

import (
	"fmt"
	"os"
	"path/filepath"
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

// writeHandleFileAtomic 把句柄原子落盘：同目录临时文件（0600）+ rename，
// 发请求前调用（#494）；中途失败时清理临时文件并 fail fast，不发请求。
func writeHandleFileAtomic(path, handle string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".aru-lease-handle-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(handle); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	tmpName = "" // 已移入目标位置，不再清理
	return nil
}

// emitLeaseHandleHint 在请求已发出后的失败路径上向 stderr 输出一行句柄
// 恢复指引（#494）：结果不明时调用方可直接凭前置句柄 GET/release，不会
// 被自己 BUSY 自锁。Stderr 是可选字段（部分嵌入环境不设），为空时跳过。
func emitLeaseHandleHint(env *Env, handle string) {
	if env.Stderr == nil {
		return
	}
	fmt.Fprintf(env.Stderr, "lease handle %s was generated before this request; the gateway may have created the lease - recover with: aru lease get --lease %s or aru lease release --lease %s\n", handle, handle, handle)
}

func init() {
	Register(Op{
		Name:    "lease.acquire",
		Use:     "lease acquire",
		Summary: "Acquire a lease on a device and its resources.",
		Params: []Param{
			{Name: "device", Flag: "device", Schema: "string", Help: "device name"},
			{Name: "holder", Flag: "holder", Required: true, Schema: "string", Help: "holder label, for example session or dispatch id"},
			{Name: "platform", Flag: "platform", Schema: "string", Help: "device platform selector, for example darwin"},
			{Name: "tag", Flag: "tag", Schema: "string", Help: "device tag selector, comma-separated"},
			{Name: "desktop", Flag: "desktop", Schema: "bool", Help: "request the desktop:agent-desktop resource"},
			{Name: "browser", Flag: "browser", Schema: "string", Help: "browser shorthand, for example webbridge:work or ego:work#2"},
			{Name: "resource", Flag: "resource", Schema: "string", Help: "extra resource names, comma-separated"},
			{Name: "ttl", Flag: "ttl", Schema: "string", Help: "lease TTL duration, for example 30m"},
			{Name: "wait", Flag: "wait", Schema: "string", Help: "queue wait duration, for example 60s"},
			{Name: "handle-file", Flag: "handle-file", Schema: "string", Help: "write the lease handle to this file (0600) before sending the request"},
		},
		Run: func(env *Env, args map[string]string) error {
			// 设备选择器：设备名、平台或标签三选一。
			if args["holder"] == "" {
				return proto.NewError(proto.BAD_REQUEST, "--holder required")
			}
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
			body := map[string]any{"resources": resources, "holder": args["holder"]}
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
			// #494 客户端前置生成句柄：请求发出前句柄已在调用方手里；
			// 请求体只带 lease_id 与 secret 哈希，网关不再生成、不返回 secret。
			leaseID, secret, err := proto.NewLeaseHandle()
			if err != nil {
				return err
			}
			handle := leaseID + "." + secret
			if path := args["handle-file"]; path != "" {
				if err := writeHandleFileAtomic(path, handle); err != nil {
					return err
				}
			}
			body["lease_id"] = leaseID
			body["holder_key_hash"] = proto.HashLeaseSecret(secret)
			timeout := 60 * time.Second
			if wait > 0 {
				// 排队是长连接，不受默认 60 秒客户端超时影响（排队上限由
				// 服务端与旗标约束）。
				timeout = 0
			}
			c, cerr := envClient(env, timeout)
			if cerr != nil {
				return cerr
			}
			var out map[string]any
			var requestErr error
			if env.Context != nil {
				requestErr = c.DoContext(env.Context, "POST", "/v1/leases", body, &out)
			} else {
				requestErr = c.Do("POST", "/v1/leases", body, &out)
			}
			if requestErr != nil {
				// 请求已发出：网关可能已建租约。句柄在本地（前置生成），
				// 输出一行恢复指引，调用方可直接凭句柄 GET/release 认领（#494）。
				emitLeaseHandleHint(env, handle)
				return requestErr
			}
			// 对外 JSON 形状向后一致：网关响应不再含 lease，客户端本地填入
			// 前置句柄（#494）。
			out["lease"] = handle
			if err := printJSON(env, out); err != nil {
				emitLeaseHandleHint(env, handle)
				return err
			}
			return nil
		},
	})
	Register(Op{
		Name:    "lease.renew",
		Use:     "lease renew",
		Summary: "Renew a lease, optionally setting a new TTL.",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
			{Name: "ttl", Flag: "ttl", Schema: "string", Help: "new TTL duration, for example 30m"},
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
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/leases/renew", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "lease.extend",
		Use:     "lease extend",
		Summary: "Add resources to a lease or refresh its TTL.",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
			{Name: "add", Flag: "add", Schema: "string", Help: "resource names to add, comma-separated"},
			{Name: "ttl", Flag: "ttl", Schema: "string", Help: "new TTL duration, for example 30m"},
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
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/leases/extend", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "lease.release",
		Use:     "lease release",
		Summary: "Release a lease, or one resource on it.",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
			{Name: "resource", Flag: "resource", Schema: "string", Help: "release only this resource"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"lease_id": args["lease"]}
			if args["resource"] != "" {
				body["resource"] = args["resource"]
			}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/leases/release", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "lease.clear_quarantine",
		Use:     "lease clear-quarantine",
		Summary: "Clear quarantine caused by this lease (restart/expired only; revoked needs admin).",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
		},
		Run: func(env *Env, args map[string]string) error {
			body := map[string]any{"lease": args["lease"]}
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/leases/clear-quarantine", body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "lease.get",
		Use:     "lease get",
		Summary: "Show the current state of a lease.",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("GET", "/v1/leases/"+args["lease"], nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
