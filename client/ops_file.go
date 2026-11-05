package client

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	Register(Op{
		Name:       "file.put",
		Use:        "file put",
		Positional: "path",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
			{Name: "resource", Flag: "resource", Schema: "string"},
			{Name: "executable", Flag: "executable", Schema: "bool"},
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
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			resp, err := c.Stream(http.MethodPost, "/v1/files?"+q.Encode(), f, fi.Size())
			if err != nil {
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
		Name:       "file.get",
		Use:        "file get",
		Positional: "id",
		Params: []Param{
			{Name: "out", Flag: "out", Required: true, Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			resp, err := c.Stream(http.MethodGet, "/v1/files/"+url.PathEscape(args["id"]), nil, -1)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			out, err := os.Create(args["out"])
			if err != nil {
				return err
			}
			h := sha256.New()
			_, copyErr := io.Copy(io.MultiWriter(out, h), resp.Body)
			closeErr := out.Close()
			if copyErr != nil {
				_ = os.Remove(args["out"])
				return copyErr
			}
			if closeErr != nil {
				_ = os.Remove(args["out"])
				return closeErr
			}
			if got := hex.EncodeToString(h.Sum(nil)); got != resp.Header.Get("X-ARU-SHA256") {
				_ = os.Remove(args["out"])
				return proto.NewError(proto.FILE_HASH_MISMATCH, "downloaded file hash mismatch")
			}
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
