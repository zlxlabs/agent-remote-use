package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// verifyFileIntegrity 是 CLI file get 与 MCP file_get 共用的 SHA-256 与长度校验。
// 头缺失或与实际字节不符一律 FILE_HASH_MISMATCH。
func verifyFileIntegrity(gotSHA string, gotSize int64, hdr http.Header) error {
	if gotSHA != hdr.Get("X-ARU-SHA256") || hdr.Get("X-ARU-Size") != strconv.FormatInt(gotSize, 10) {
		return proto.NewError(proto.FILE_HASH_MISMATCH, "downloaded file hash or size mismatch")
	}
	return nil
}

func init() {
	Register(Op{
		Name:           "file.put",
		Use:            "file put",
		Summary:        "Upload a local file onto a leased resource.",
		Positional:     "path",
		PositionalHelp: "local file to upload",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle (env ARU_LEASE)"},
			{Name: "resource", Flag: "resource", Schema: "string", Help: "target resource on the lease"},
			{Name: "executable", Flag: "executable", Schema: "bool", Help: "mark the uploaded file executable"},
		},
		Run: func(env *Env, args map[string]string) error {
			f, err := os.Open(args["path"])
			if err != nil {
				return err
			}
			defer f.Close()
			fi, err := f.Stat()
			if err != nil {
				return err
			}
			q := url.Values{}
			q.Set("lease", args["lease"])
			q.Set("name", filepath.Base(args["path"]))
			if args["resource"] != "" {
				q.Set("resource", args["resource"])
			}
			// RunCLI 的 bool flag 非空即为真（"1"）；之前判 == "true"
			// 使 --executable 从未生效（e2e 实证）。
			if args["executable"] != "" {
				q.Set("executable", "true")
			}
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			ctx := env.Context
			if ctx == nil {
				ctx = context.Background()
			}
			resp, err := c.StreamWithContext(ctx, http.MethodPost, "/v1/files?"+q.Encode(), f, fi.Size())
			if err != nil {
				if env.Context != nil && errors.Is(env.Context.Err(), context.DeadlineExceeded) {
					return proto.NewError(proto.INTERNAL, "MCP_TIMEOUT: file_put exceeded return budget")
				}
				return err
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				return err
			}
			var out proto.FilePutResponse
			if err := json.Unmarshal(raw, &out); err != nil {
				return proto.NewError(proto.INTERNAL, "invalid gateway response: "+err.Error())
			}
			return printJSON(env, out)
		},
	})
	Register(Op{
		Name:           "file.get",
		Use:            "file get",
		Summary:        "Download a file by id to a local path.",
		Positional:     "id",
		PositionalHelp: "file id returned by file put or a call result",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string", Help: "lease handle the file belongs to (env ARU_LEASE)"},
			{Name: "out", Flag: "out", Required: true, Schema: "string", Help: "destination file path, not a directory"},
		},
		Run: func(env *Env, args map[string]string) error {
			// --out 是目录时明确报错，不进下载流程。
			if fi, err := os.Stat(args["out"]); err == nil && fi.IsDir() {
				return proto.NewError(proto.BAD_REQUEST, "out path "+args["out"]+" is a directory")
			}
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
			resp, err := c.Stream(http.MethodGet, "/v1/files/"+url.PathEscape(args["id"])+"?lease="+url.QueryEscape(args["lease"]), nil, -1)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			// 原子落盘：先写同目录临时文件（同目录保证 rename 同文件系统），
			// 校验通过再 rename；任何失败只删临时文件，绝不删 --out 原有文件。
			tmp, err := os.CreateTemp(filepath.Dir(args["out"]), filepath.Base(args["out"])+".aru-tmp-*")
			if err != nil {
				return err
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
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if err := verifyFileIntegrity(hex.EncodeToString(h.Sum(nil)), n, resp.Header); err != nil {
				return err
			}
			if err := os.Chmod(tmpName, 0o600); err != nil {
				return err
			}
			if err := os.Rename(tmpName, args["out"]); err != nil {
				return err
			}
			cleanup = false
			fi, err := os.Stat(args["out"])
			if err != nil {
				return err
			}
			return printJSON(env, map[string]any{
				"file_id": args["id"],
				"sha256":  hex.EncodeToString(h.Sum(nil)),
				"size":    fi.Size(),
				"out":     args["out"],
			})
		},
	})
}
