package client

import (
	"context"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// buildExecArgs 组装 exec 调用的 body（CLI 与 MCP 的 device_exec 共用）：
// argv 以 \x00 连接的字符串传入；--secret-arg name=value 以 \x00 连接；
// --timeout 进程超时（默认 10 分钟、上限 30 分钟由网关与节点把关）。
// resource/tool 固定 exec 资源上的 exec 动作。
func buildExecArgs(args map[string]string) (map[string]any, error) {
	argvRaw := args["argv"]
	if argvRaw == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "exec requires a command after --")
	}
	argv := strings.Split(argvRaw, "\x00")
	if len(argv) == 0 || argv[0] == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "exec requires a command after --")
	}
	body := map[string]any{"argv": argv}
	if args["timeout"] != "" {
		d, err := parseDurationFlag(args["timeout"])
		if err != nil {
			return nil, err
		}
		if d > proto.MaxCallTimeout {
			return nil, proto.NewError(proto.BAD_REQUEST, "timeout exceeds the 30 minute limit")
		}
		body["timeout_seconds"] = int64(d / time.Second)
	}
	if args["secret_arg"] != "" {
		secrets := map[string]string{}
		for _, kv := range strings.Split(args["secret_arg"], "\x00") {
			name, value, ok := strings.Cut(kv, "=")
			if !ok || name == "" {
				return nil, proto.NewError(proto.BAD_REQUEST, "--secret-arg expects name=value")
			}
			secrets[name] = value
		}
		body["secrets"] = secrets
	}
	return body, nil
}

func init() {
	Register(Op{
		Name:     "exec",
		Use:      "exec",
		Summary:  "Run a command on the leased exec resource.",
		ArgsName: "argv",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
			{Name: "timeout", Flag: "timeout", Schema: "string", Help: "process timeout duration, for example 10m; max 30m"},
			{Name: "secret_arg", Flag: "secret-arg", Schema: "multi", Help: "repeatable secret name=value passed to the process"},
			{Name: "call_id", Flag: "call-id", Schema: "string", Help: "caller-chosen call id; generated if omitted"},
			// MCP 侧的 argv 数组（RunCLI 用 -- 后的变长参数填同一键）。
			{Name: "argv", Flag: "argv", Schema: "array", Help: "command and arguments after --"},
		},
		Run: func(env *Env, args map[string]string) error {
			callID := args["call_id"]
			if callID == "" {
				id, err := proto.NewID("c_")
				if err != nil {
					return err
				}
				callID = id
			}
			params, err := buildExecArgs(args)
			if err != nil {
				return err
			}
			// call_id 由 submitCall 统一写入 body；响应丢失时错误保留它。
			body := map[string]any{
				"lease_id": args["lease"],
				"resource": "exec",
				"tool":     "exec",
				"params":   params,
			}
			// CLI 默认阻塞等待（设计）：等网关的最终响应；服务端 exec
			// 等待上限 10 分钟，超时返回 RESULT_UNKNOWN 后 Agent 自行轮询。
			var out map[string]any
			c, cerr := envClient(env, callHTTPTimeout)
			if cerr != nil {
				return cerr
			}
			if err := submitCall(context.Background(), c, callID, body, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:    "call cancel",
		Use:     "call cancel",
		Summary: "Cancel an in-flight call by id.",
		Params: []Param{
			{Name: "id", Flag: "id", Required: true, Schema: "string", Help: "call id"},
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle of the lease the call ran on (env ARU_LEASE)"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if err := c.Do("POST", "/v1/calls/"+args["id"]+"/cancel", map[string]any{"lease": args["lease"]}, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
