package client

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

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
			c := env.client()
			resp, err := c.Stream(http.MethodGet, "/v1/leases/"+url.PathEscape(args["lease"])+"/evidence?"+q.Encode(), nil, -1)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			outDir := args["out"]
			files, missing, records, err := unpackEvidence(resp.Body, outDir)
			if err != nil {
				return err
			}
			return printJSON(env, map[string]any{
				"lease": args["lease"], "out": outDir, "files": files, "content_missing": missing, "file_records_missing": records,
			})
		},
	})
}

func unpackEvidence(body io.Reader, outDir string) (files int, missing, records []string, err error) {
	outDir, err = filepath.Abs(outDir)
	if err != nil {
		return 0, nil, nil, err
	}
	// 在最近的已有目录暂存；输出目录本身可能是一个挂载点，不能固定用它的父目录。
	base := outDir
	for {
		if _, err := os.Stat(base); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(base) == base {
			return 0, nil, nil, err
		}
		base = filepath.Dir(base)
	}
	stage, err := os.MkdirTemp(base, ".aru-evidence-")
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() {
		if cleanupErr := os.RemoveAll(stage); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()
	files, err = extractEvidence(body, stage)
	if err != nil {
		return 0, nil, nil, err
	}
	var missingPaths []string
	missing, missingPaths, records, err = verifyUnpackedEvidence(stage)
	if err != nil {
		return 0, nil, nil, err
	}
	if base != outDir {
		if err := os.MkdirAll(filepath.Dir(outDir), 0o700); err != nil {
			return 0, nil, nil, err
		}
		return files, missing, records, os.Rename(stage, outDir)
	}
	// 已有目录（包括 --out .）只发布包内成员，不替换目录或删除其他文件。
	root, err := os.OpenRoot(outDir)
	if err != nil {
		return 0, nil, nil, err
	}
	defer root.Close()
	return files, missing, records, publishEvidenceReserved(root, filepath.Base(stage), missingPaths, root.Link)
}

// publishEvidenceReserved owns the missing-file directories until publication succeeds.
func publishEvidenceReserved(root *os.Root, stage string, missingPaths []string, link func(string, string) error) (err error) {
	var created []string
	defer func() {
		if err != nil {
			for i := len(created) - 1; i >= 0; i-- {
				if cleanupErr := root.Remove(created[i]); cleanupErr != nil {
					err = errors.Join(err, cleanupErr)
				}
			}
		}
	}()
	if len(missingPaths) > 0 {
		if mkdirErr := root.Mkdir("files", 0o700); mkdirErr == nil {
			created = append(created, "files")
		} else if errors.Is(mkdirErr, fs.ErrExist) {
			info, statErr := root.Lstat("files")
			if statErr != nil {
				return statErr
			}
			if !info.IsDir() {
				return proto.NewError(proto.BAD_REQUEST, "evidence output member already exists: files")
			}
		} else {
			return mkdirErr
		}
	}
	for _, path := range missingPaths {
		dir := filepath.Dir(path)
		if mkdirErr := root.Mkdir(dir, 0o700); mkdirErr != nil {
			if errors.Is(mkdirErr, fs.ErrExist) {
				return proto.NewError(proto.BAD_REQUEST, "evidence output member already exists: "+filepath.ToSlash(dir))
			}
			return mkdirErr
		}
		created = append(created, dir)
	}
	return publishEvidence(root, stage, link)
}

func extractEvidence(body io.Reader, stage string) (int, error) {
	tr := tar.NewReader(body)
	files := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return 0, err
		}
		name := filepath.FromSlash(hdr.Name)
		if !filepath.IsLocal(name) {
			return 0, proto.NewError(proto.BAD_REQUEST, "evidence entry escapes out dir: "+hdr.Name)
		}
		target := filepath.Join(stage, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return 0, err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return 0, err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return 0, err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return 0, err
			}
			files++
		default:
			// 证据包只含目录与常规文件；其他类型跳过不落盘。
		}
	}
}

func verifyUnpackedEvidence(outDir string) ([]string, []string, []string, error) {
	raw, err := os.ReadFile(filepath.Join(outDir, "evidence.json"))
	if err != nil {
		return nil, nil, nil, proto.NewError(proto.EVIDENCE_INCOMPLETE, "evidence.json missing after unpack")
	}
	var rec struct {
		FileRecordsMissing []string `json:"file_records_missing"`
		Files              []struct {
			FileID         string `json:"file_id"`
			Name           string `json:"name"`
			Kind           string `json:"kind"`
			SHA256         string `json:"sha256"`
			Size           int64  `json:"size"`
			ContentMissing bool   `json:"content_missing"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, nil, nil, proto.NewError(proto.EVIDENCE_INCOMPLETE, "evidence.json invalid")
	}
	missing := []string{}
	paths := []string{}
	for _, f := range rec.Files {
		if !filepath.IsLocal(f.FileID) || f.FileID == "." || filepath.Base(f.FileID) != f.FileID ||
			!filepath.IsLocal(f.Name) || !proto.ValidFileName(f.Name) {
			return nil, nil, nil, proto.NewError(proto.EVIDENCE_INCOMPLETE, "invalid evidence member path in manifest")
		}
		rel := filepath.Join("files", f.FileID, f.Name)
		if f.ContentMissing {
			if f.Kind != "input" {
				return nil, nil, nil, proto.NewError(proto.EVIDENCE_INCOMPLETE, "missing content is not an input: "+f.FileID)
			}
			_, err := os.Stat(filepath.Join(outDir, rel))
			if err == nil {
				return nil, nil, nil, proto.NewError(proto.EVIDENCE_INCOMPLETE, "unexpected evidence member: "+filepath.ToSlash(rel))
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, nil, nil, err
			}
			missing = append(missing, f.FileID)
			paths = append(paths, rel)
			continue
		}
		data, err := os.ReadFile(filepath.Join(outDir, rel))
		if err != nil {
			return nil, nil, nil, proto.NewError(proto.EVIDENCE_INCOMPLETE, "evidence member missing: "+filepath.ToSlash(rel))
		}
		if int64(len(data)) != f.Size {
			return nil, nil, nil, proto.NewError(proto.FILE_HASH_MISMATCH, "evidence member size mismatch: "+filepath.ToSlash(rel))
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != f.SHA256 {
			return nil, nil, nil, proto.NewError(proto.FILE_HASH_MISMATCH, "evidence member hash mismatch: "+filepath.ToSlash(rel))
		}
	}
	return missing, paths, rec.FileRecordsMissing, nil
}
