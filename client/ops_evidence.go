package client

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
		Name:           "evidence",
		Use:            "evidence",
		Summary:        "Download the evidence bundle for a lease.",
		Positional:     "lease",
		PositionalHelp: "lease handle",
		Params: []Param{
			{Name: "out", Flag: "out", Required: true, Schema: "string", Help: "directory to unpack the evidence tar into"},
			// Agent 自报（提交号、构建说明），证据里单独标注，不签名。
			{Name: "commit", Flag: "commit", Schema: "string", Help: "optional commit id recorded in the bundle"},
			{Name: "notes", Flag: "notes", Schema: "string", Help: "optional notes recorded in the bundle"},
		},
		Run: func(env *Env, args map[string]string) error {
			q := url.Values{}
			if args["commit"] != "" {
				q.Set("commit", args["commit"])
			}
			if args["notes"] != "" {
				q.Set("notes", args["notes"])
			}
			c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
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
			if err := verifyUnpackedEvidence(outDir); err != nil {
				return err
			}
			return printJSON(env, map[string]any{
				"lease": args["lease"], "out": outDir, "files": files,
			})
		},
	})
}

func verifyUnpackedEvidence(outDir string) error {
	raw, err := os.ReadFile(filepath.Join(outDir, "evidence.json"))
	if err != nil {
		return proto.NewError(proto.EVIDENCE_INCOMPLETE, "evidence.json missing after unpack")
	}
	var rec struct {
		Files []struct {
			FileID string `json:"file_id"`
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return proto.NewError(proto.EVIDENCE_INCOMPLETE, "evidence.json invalid")
	}
	for _, f := range rec.Files {
		rel := filepath.Join("files", f.FileID, f.Name)
		data, err := os.ReadFile(filepath.Join(outDir, rel))
		if err != nil {
			return proto.NewError(proto.EVIDENCE_INCOMPLETE, "evidence member missing: "+filepath.ToSlash(rel))
		}
		if int64(len(data)) != f.Size {
			return proto.NewError(proto.FILE_HASH_MISMATCH, "evidence member size mismatch: "+filepath.ToSlash(rel))
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != f.SHA256 {
			return proto.NewError(proto.FILE_HASH_MISMATCH, "evidence member hash mismatch: "+filepath.ToSlash(rel))
		}
	}
	return nil
}
