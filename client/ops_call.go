package client

import (
	"context"
	"encoding/json"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// callHTTPTimeout 要覆盖网关服务端 30 分钟调用上限，并留 30 秒给 HTTP 响应返回；
// 否则客户端会先超时，拿不到网关对超时调用返回的 RESULT_UNKNOWN。
const callHTTPTimeout = proto.MaxCallTimeout + 30*time.Second

// call 与 call result 的响应（首次响应、重复提交、call result 三者同一投影）：
// 正常时 result 是工具结果原文；大结果引用不展开时响应顶层另带两个字段——
// result_file 是被引用的结果文件 ID（可用 file get 读取），result_error 是
// 原因：too_large（结果超过 WS 单条上限 16 MiB）或 NOT_FOUND / INTERNAL
// （结果文件丢失、读失败）。这两种情况 call status 都保持工具的真实终态，
// 不把交付问题报成调用失败。

func init() {
	Register(Op{
		Name:    "call",
		Use:     "call",
		Summary: "Invoke a tool on a leased resource.",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
			{Name: "resource", Flag: "resource", Required: true, Schema: "string", Help: "resource that owns the tool"},
			{Name: "tool", Flag: "tool", Required: true, Schema: "string", Help: "tool name declared by the adapter"},
			{Name: "params", Flag: "params", Required: true, Schema: "json", Help: "JSON object of tool parameters"},
			{Name: "call_id", Flag: "call-id", Schema: "string", Help: "caller-chosen call id; generated if omitted"},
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
			// call_id 由 submitCall 统一写入 body；响应丢失时错误保留它。
			body := map[string]any{
				"lease_id": args["lease"],
				"resource": args["resource"],
				"tool":     args["tool"],
				"params":   json.RawMessage(args["params"]),
			}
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
		Name:    "call result",
		Use:     "call result",
		Summary: "Fetch the result of a previous call by id.",
		Params: []Param{
			{Name: "id", Flag: "id", Required: true, Schema: "string", Help: "call id"},
		},
		Run: func(env *Env, args map[string]string) error {
			var out map[string]any
			c, cerr := envClient(env, callHTTPTimeout)
			if cerr != nil {
				return cerr
			}
			if err := c.Do("GET", "/v1/calls/"+args["id"], nil, &out); err != nil {
				return err
			}
			return printJSON(env, out)
		},
	})
}
