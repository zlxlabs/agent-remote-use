package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// fsPullResult 是 fs pull 调用结果的投影；file 已被节点 finishStage 换成
// aru-file ID，name 是远端文件 basename。
type fsPullResult struct {
	File          string `json:"file"`
	Name          string `json:"name"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
	SourceChanged bool   `json:"source_changed"`
}

// fsPushResult 是 fs push 调用结果的投影。
type fsPushResult struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Version string `json:"version"`
}

// fsCallResponse 是首次响应、重复提交与 call result 的同一投影（calls 行）。
type fsCallResponse struct {
	CallID string          `json:"call_id"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

// callFailureText 把失败调用的 error 文本（节点 callFailed 产出的
// "CODE: message" 原文）还原成结构化 proto 错误，CLI 与 MCP 共用。
// 还原不出冒号结构时保原文走 INTERNAL，不吞错误类别。
func callFailureText(errText string) error {
	if code, msg, ok := strings.Cut(errText, ": "); ok && code != "" && code == strings.ToUpper(code) {
		return proto.NewError(code, msg)
	}
	return proto.NewError(proto.INTERNAL, errText)
}

// fsCallSync 同步发起一次 fs 调用并等待网关的最终响应（服务端 fs 等待上限
// 10 分钟）；工具失败时把真实错误码透传给调用方，绝不自动重发。
func fsCallSync(env *Env, leaseHandle, tool string, params map[string]any) (json.RawMessage, error) {
	callID, err := proto.NewID("c_")
	if err != nil {
		return nil, err
	}
	// call_id 由 submitCall 统一写入 body；响应丢失时错误保留它。
	body := map[string]any{
		"lease_id": leaseHandle,
		"resource": fsdecl.Resource, "tool": tool, "params": params,
	}
	var out fsCallResponse
	c, cerr := envClient(env, callHTTPTimeout)
	if cerr != nil {
		return nil, cerr
	}
	if err := submitCall(context.Background(), c, callID, body, &out); err != nil {
		return nil, err
	}
	if out.Status == proto.RESULT_UNKNOWN || out.Status == proto.CallRunning {
		return nil, &UncertainCallError{CallID: callID, Status: out.Status}
	}
	if out.Status != proto.CallSucceeded {
		return nil, callFailureText(out.Error)
	}
	return out.Result, nil
}

// fsUploadFrom 把本地文件上传到网关文件存储（fs push 的第一步）。
func fsUploadFrom(ctx context.Context, env *Env, c *Client, leaseHandle, localPath string) (proto.FilePutResponse, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return proto.FilePutResponse{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return proto.FilePutResponse{}, err
	}
	q := url.Values{}
	q.Set("lease", leaseHandle)
	q.Set("name", filepath.Base(localPath))
	q.Set("resource", fsdecl.Resource)
	resp, err := c.StreamWithContext(ctx, http.MethodPost, "/v1/files?"+q.Encode(), f, fi.Size())
	if err != nil {
		return proto.FilePutResponse{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return proto.FilePutResponse{}, err
	}
	var out proto.FilePutResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return proto.FilePutResponse{}, proto.NewError(proto.INTERNAL, "invalid gateway response: "+err.Error())
	}
	return out, nil
}

// fsDownloadTo 把 aru-file ID 下载到 --out：原子落盘，双重校验（网关响应头
// 与 pull 结果声明的 sha256 必须都等于实际字节），任何失败只删临时文件。
// ctx 由调用方决定：CLI 用背景，MCP 用返回预算截短。wantSHA 为空时拒绝
// 下载：没有声明哈希就不存在「校验通过」的落盘（finding 3）。
func fsDownloadTo(ctx context.Context, c *Client, leaseHandle, fileID, wantSHA, out string) (int64, error) {
	if wantSHA == "" {
		return 0, proto.NewError(proto.FILE_HASH_MISMATCH, "fs pull result declares no sha256; refusing an unverifiable download")
	}
	if fi, err := os.Stat(out); err == nil && fi.IsDir() {
		return 0, proto.NewError(proto.BAD_REQUEST, "out path "+out+" is a directory")
	}
	resp, err := c.StreamWithContext(ctx, http.MethodGet, "/v1/files/"+url.PathEscape(fileID)+"?lease="+url.QueryEscape(leaseHandle), nil, -1)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(filepath.Dir(out), filepath.Base(out)+".aru-tmp-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), resp.Body)
	closeErr := tmp.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if err := verifyFileIntegrity(hex.EncodeToString(h.Sum(nil)), n, resp.Header); err != nil {
		return 0, err
	}
	if hex.EncodeToString(h.Sum(nil)) != wantSHA {
		return 0, proto.NewError(proto.FILE_HASH_MISMATCH, "pulled file hash does not match the fs pull result")
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, out); err != nil {
		return 0, err
	}
	cleanup = false
	return n, nil
}

func init() {
	Register(Op{
		Name:           "fs.pull",
		Use:            "fs pull",
		Summary:        "Pull a remote file losslessly onto this machine via the leased fs resource.",
		Positional:     "path",
		PositionalHelp: "absolute remote file path",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
			{Name: "out", Flag: "out", Required: true, Schema: "string", Help: "destination file path, not a directory"},
			{Name: "max_bytes", Flag: "max-bytes", Schema: "int", Help: "reject files larger than this many bytes"},
		},
		Run: func(env *Env, args map[string]string) error {
			params := map[string]any{"path": args["path"]}
			if args["max_bytes"] != "" {
				n, err := strconv.ParseInt(args["max_bytes"], 10, 64)
				if err != nil {
					return proto.NewError(proto.BAD_REQUEST, "invalid --max-bytes "+args["max_bytes"])
				}
				params["max_bytes"] = n
			}
			result, err := fsCallSync(env, args["lease"], "pull", params)
			if err != nil {
				return err
			}
			var pr fsPullResult
			if err := json.Unmarshal(result, &pr); err != nil {
				return proto.NewError(proto.INTERNAL, "invalid fs pull result: "+err.Error())
			}
			if pr.File == "" {
				return proto.NewError(proto.INTERNAL, "fs pull result missing file id")
			}
			if pr.SHA256 == "" {
				return proto.NewError(proto.INTERNAL, "fs pull result missing sha256")
			}
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			if _, err := fsDownloadTo(context.Background(), c, args["lease"], pr.File, pr.SHA256, args["out"]); err != nil {
				return err
			}
			return printJSON(env, map[string]any{
				"file_id": pr.File, "name": pr.Name, "size": pr.Size, "sha256": pr.SHA256,
				"source_changed": pr.SourceChanged, "out": args["out"],
			})
		},
	})
	Register(Op{
		Name:           "fs.push",
		Use:            "fs push",
		Summary:        "Upload a local file onto a leased fs resource at an absolute remote path.",
		Positional:     "path",
		PositionalHelp: "local file to place on the device",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
			{Name: "dest", Flag: "dest", Required: true, Schema: "string", Help: "absolute destination path on the device"},
			{Name: "if_exists", Flag: "if-exists", Schema: "string", Help: "fail or replace (default fail)"},
			{Name: "expected_version", Flag: "expected-version", Schema: "string", Help: "required current file version for replace"},
		},
		Run: func(env *Env, args map[string]string) error {
			ctx := env.Context
			if ctx == nil {
				ctx = context.Background()
			}
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			put, err := fsUploadFrom(ctx, env, c, args["lease"], args["path"])
			if err != nil {
				if env.Context != nil && errors.Is(env.Context.Err(), context.DeadlineExceeded) {
					return proto.NewError(proto.INTERNAL, "MCP_TIMEOUT: fs_push exceeded return budget")
				}
				return err
			}
			params := map[string]any{"source": proto.FileRefPrefix + put.FileID, "path": args["dest"]}
			if args["if_exists"] != "" {
				params["if_exists"] = args["if_exists"]
			}
			if args["expected_version"] != "" {
				params["expected_version"] = args["expected_version"]
			}
			result, err := fsCallSync(env, args["lease"], "push", params)
			if err != nil {
				return err
			}
			var pr fsPushResult
			if err := json.Unmarshal(result, &pr); err != nil {
				return proto.NewError(proto.INTERNAL, "invalid fs push result: "+err.Error())
			}
			return printJSON(env, map[string]any{
				"file_id": put.FileID, "path": pr.Path, "size": pr.Size, "sha256": pr.SHA256, "version": pr.Version,
			})
		},
	})
}

// fsCallUntil 以 wait=false 发起 fs 调用并在预算内轮询终态；返回原始响应。
// 超预算时返回运行中状态（调用已发出，至多一次，绝不重发）。
func fsCallUntil(env *Env, leaseHandle, tool string, params map[string]any, deadline time.Time, interval time.Duration, now func() time.Time) (fsCallResponse, error) {
	if !now().Before(deadline) {
		// 预算在派发前已耗尽：调用从未尝试，明确报 MCP_TIMEOUT，不冒充
		// RESULT_UNKNOWN（finding 5）。
		return fsCallResponse{}, proto.NewError(proto.INTERNAL, "MCP_TIMEOUT: fs_"+tool+" return budget exhausted before dispatch")
	}
	callID, err := proto.NewID("c_")
	if err != nil {
		return fsCallResponse{}, err
	}
	body := map[string]any{
		"lease_id": leaseHandle,
		"resource": fsdecl.Resource, "tool": tool, "params": params,
		"wait": false,
	}
	c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var out fsCallResponse
	if err := submitCall(ctx, c, callID, body, &out); err != nil {
		var uce *UncertainCallError
		if errors.As(err, &uce) {
			return fsCallResponse{CallID: callID, Status: proto.RESULT_UNKNOWN}, nil
		}
		return fsCallResponse{}, err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for out.Status == proto.CallRunning || out.Status == proto.CallUnknown {
		if !now().Before(deadline) {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return out, nil
		case <-ticker.C:
		}
		var poll fsCallResponse
		if err := c.DoContext(ctx, "GET", "/v1/calls/"+out.CallID, nil, &poll); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return out, nil
			}
			return fsCallResponse{}, err
		}
		out = poll
	}
	return out, nil
}

// fsPullMCP 是 MCP fs_pull：预算内完成 pull 调用与下载，落盘到保留原文件名
// 的临时子目录并返回路径与元信息；超预算时返回 RUNNING，Agent 用 call_result
// 查到 file_id 后可自行 file_get。
func fsPullMCP(env *Env, args map[string]string, deadline time.Time, now func() time.Time) (mcpToolResult, *rpcError) {
	params := map[string]any{"path": args["path"]}
	if args["max_bytes"] != "" {
		n, err := strconv.ParseInt(args["max_bytes"], 10, 64)
		if err != nil {
			return mcpToolError(proto.NewError(proto.BAD_REQUEST, "max_bytes must be an integer")), nil
		}
		params["max_bytes"] = n
	}
	out, err := fsCallUntil(env, args["lease"], "pull", params, deadline, mcpPollInterval, now)
	if err != nil {
		return mcpToolError(err), nil
	}
	if out.Status != proto.CallSucceeded {
		if out.Status == proto.RESULT_UNKNOWN {
			// POST 未确认送达（可能已产生调用）：不能重发，Agent 用 call_result 查。
			return mcpCallResultUnknown(out.CallID), nil
		}
		if out.Status == proto.CallRunning || out.Status == proto.CallUnknown {
			return mcpRunningResult(out.CallID, out.Status), nil
		}
		return mcpToolError(callFailureText(out.Error)), nil
	}
	var pr fsPullResult
	if err := json.Unmarshal(out.Result, &pr); err != nil {
		return mcpToolError(proto.NewError(proto.INTERNAL, "invalid fs pull result: "+err.Error())), nil
	}
	if pr.File == "" {
		return mcpToolError(proto.NewError(proto.INTERNAL, "fs pull result missing file id")), nil
	}
	if pr.SHA256 == "" {
		return mcpToolError(proto.NewError(proto.INTERNAL, "fs pull result missing sha256")), nil
	}
	// 落盘到保留原文件名的临时子目录；流式下载与双重哈希校验走与 CLI 共用
	// 的 fsDownloadTo（不把整个文件读进内存）。
	tempDir, err := os.MkdirTemp(os.TempDir(), "aru-fs-pull-*")
	if err != nil {
		return mcpToolError(err), nil
	}
	name := pr.Name
	if !proto.ValidFileName(name) {
		name = safeMCPFileName("", pr.File)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
	if _, derr := fsDownloadTo(ctx, c, args["lease"], pr.File, pr.SHA256, filepath.Join(tempDir, name)); derr != nil {
		_ = os.RemoveAll(tempDir)
		base := mcpTransferError(ctx, "fs_pull", derr)
		// 调用已成功、文件 ID 已产生：错误里带出 call_id/file_id，让 Agent
		// 直接用 file_get 续取而不重发 fs_pull（finding 4）。
		recovery := fmt.Sprintf(" [fs_pull recovery: call_id=%s file_id=%s was produced; resume with file_get, do not re-run fs_pull]", out.CallID, pr.File)
		return mcpToolResult{Content: []mcpContent{{Type: "text", Text: base.Content[0].Text + recovery}}, IsError: true}, nil
	}
	text, jerr := mcpMarshalJSON(map[string]any{
		"file_id": pr.File, "name": pr.Name, "size": pr.Size, "sha256": pr.SHA256,
		"source_changed": pr.SourceChanged, "path": filepath.Join(tempDir, name),
	})
	if jerr != nil {
		return mcpToolError(jerr), nil
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: text}}}, nil
}

// fsPushMCP 是 MCP fs_push：预算内先上传本地文件再发起 push 调用；上传阶段
// 超预算直接报 MCP_TIMEOUT（调用未发出），调用阶段超预算返回 RUNNING。
func fsPushMCP(env *Env, args map[string]string, deadline time.Time, now func() time.Time) (mcpToolResult, *rpcError) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
	put, uerr := fsUploadFrom(ctx, env, c, args["lease"], args["path"])
	if uerr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return mcpToolError(proto.NewError(proto.INTERNAL, "MCP_TIMEOUT: fs_push exceeded return budget")), nil
		}
		return mcpTransferError(ctx, "fs_push", uerr), nil
	}
	params := map[string]any{"source": proto.FileRefPrefix + put.FileID, "path": args["dest"]}
	if args["if_exists"] != "" {
		params["if_exists"] = args["if_exists"]
	}
	if args["expected_version"] != "" {
		params["expected_version"] = args["expected_version"]
	}
	out, err := fsCallUntil(env, args["lease"], "push", params, deadline, mcpPollInterval, now)
	if err != nil {
		return mcpToolError(err), nil
	}
	if out.Status != proto.CallSucceeded {
		if out.Status == proto.RESULT_UNKNOWN {
			return mcpCallResultUnknown(out.CallID), nil
		}
		if out.Status == proto.CallRunning || out.Status == proto.CallUnknown {
			return mcpRunningResult(out.CallID, out.Status), nil
		}
		return mcpToolError(callFailureText(out.Error)), nil
	}
	var pr fsPushResult
	if err := json.Unmarshal(out.Result, &pr); err != nil {
		return mcpToolError(proto.NewError(proto.INTERNAL, "invalid fs push result")), nil
	}
	text, jerr := mcpMarshalJSON(map[string]any{
		"file_id": put.FileID, "path": pr.Path, "size": pr.Size, "sha256": pr.SHA256, "version": pr.Version,
	})
	if jerr != nil {
		return mcpToolError(jerr), nil
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: text}}}, nil
}
