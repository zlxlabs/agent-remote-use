package client

import (
	"archive/tar"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	Register(Op{
		Name:       "evidence",
		Use:        "evidence",
		Positional: "lease",
		Params: []Param{
			{Name: "out", Flag: "out", Required: true, Schema: "string"},
			// Agent 自报（提交号、构建说明），证据里单独标注，不签名。
			{Name: "commit", Flag: "commit", Schema: "string"},
			{Name: "notes", Flag: "notes", Schema: "string"},
		},
		Run: func(env *Env, args map[string]string) error {
			q := url.Values{}
			if args["commit"] != "" {
				q.Set("commit", args["commit"])
			}
			if args["notes"] != "" {
				q.Set("notes", args["notes"])
			}
			c := &Client{Gateway: env.Gateway, Token: env.Token}
			resp, err := c.Stream(http.MethodGet, "/v1/leases/"+url.PathEscape(args["lease"])+"/evidence?"+q.Encode(), nil, -1)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			outDir := args["out"]
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				return err
			}
			tr := tar.NewReader(resp.Body)
			files := 0
			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
				name := hdr.Name
				// 防路径穿越：归一后必须仍在 --out 目录内。
				target := filepath.Join(outDir, filepath.FromSlash(name))
				if !strings.HasPrefix(target, filepath.Clean(outDir)+string(os.PathSeparator)) {
					return proto.NewError(proto.BAD_REQUEST, "evidence entry escapes out dir: "+name)
				}
				switch hdr.Typeflag {
				case tar.TypeDir:
					if err := os.MkdirAll(target, 0o700); err != nil {
						return err
					}
				case tar.TypeReg:
					if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
						return err
					}
					f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
					if err != nil {
						return err
					}
					_, copyErr := io.Copy(f, tr)
					closeErr := f.Close()
					if copyErr != nil {
						return copyErr
					}
					if closeErr != nil {
						return closeErr
					}
					files++
				default:
					// 证据包只含目录与常规文件；其他类型跳过不落盘。
				}
			}
			return printJSON(env, map[string]any{
				"lease": args["lease"], "out": outDir, "files": files,
			})
		},
	})
}
