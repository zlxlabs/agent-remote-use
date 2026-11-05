package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// partialError 表示工具已成功但部分文件未送达：调用返回 PARTIAL，
// 保留工具结果并列出未送达的字段，绝不记成失败。
type partialError struct {
	Result  json.RawMessage
	Missing []string
}

func (e *partialError) Error() string { return "PARTIAL: " + strings.Join(e.Missing, ",") }

// declSource 由适配器实现，暴露纯声明数据（文件字段），网关和节点共用同一声明。
type declSource interface{ Decl() proto.AdapterDecl }

func fileFieldsOf(inv Invoker, resource, tool string) (proto.FileFieldDecl, bool) {
	ds, ok := inv.(declSource)
	if !ok {
		return proto.FileFieldDecl{}, false
	}
	d := ds.Decl()
	if d.Resource != resource {
		return proto.FileFieldDecl{}, false
	}
	for _, a := range d.Actions {
		if a.Name == tool {
			return a.FileFields, true
		}
	}
	return proto.FileFieldDecl{}, false
}

// leaseDir 是租约在本节点的目录：输入文件与产物都在它下面。
func (n *Node) leaseDir(leaseID string) string {
	return filepath.Join(n.cfg.DataDir, "leases", leaseID)
}

func (n *Node) cacheFile(leaseID, fileID, path string) {
	m := n.fileCache[leaseID]
	if m == nil {
		m = make(map[string]string)
		n.fileCache[leaseID] = m
	}
	m[fileID] = path
}

func fileHTTPError(status int, body []byte) error {
	var pe proto.Error
	if err := json.Unmarshal(body, &pe); err == nil && pe.Code != "" {
		return &pe
	}
	return proto.NewError(proto.INTERNAL, fmt.Sprintf("gateway http %d: %s", status, body))
}

func (n *Node) gatewayAPI(path string) string {
	return strings.TrimSuffix(n.cfg.GatewayURL, "/") + path
}

// fetchInputFile 把占位符引用的输入文件拉到租约目录并校验哈希。
// 同一文件在同一租约内只拉一次；拉取计入在途调用、单独限时（不计入调用超时）；
// 每块数据后复核租约，回收开始即中止（LEASE_EXPIRED），上游不会启动。
func (n *Node) fetchInputFile(env *callEnv, fileID string) (string, error) {
	if _, ok := env.n.lookupLease(env.LeaseID); !ok {
		return "", proto.NewError(proto.LEASE_EXPIRED, "lease released before fetch")
	}
	n.fileMu.Lock()
	defer n.fileMu.Unlock()
	if cache := n.fileCache[env.LeaseID]; cache != nil {
		if p, ok := cache[fileID]; ok {
			return p, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), n.fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.gatewayAPI("/v1/node/files/"+url.PathEscape(fileID)), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+n.cfg.Token)
	resp, err := n.httpClient.Do(req)
	if err != nil {
		return "", proto.NewError(proto.INTERNAL, "fetch file: "+err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return "", fileHTTPError(resp.StatusCode, body)
	}
	name, err := url.QueryUnescape(resp.Header.Get("X-ARU-File-Name"))
	if err != nil || !proto.ValidFileName(name) {
		return "", proto.NewError(proto.INVALID_FILE_NAME, "gateway sent invalid file name")
	}
	expect := resp.Header.Get("X-ARU-SHA256")
	// --executable 上传的文件保留执行位（设计文件通道：需要执行位时加
	// --executable），exec 适配器直接以该路径作 argv[0] 启动。
	executable := resp.Header.Get("X-ARU-Executable") == "1"
	dir := filepath.Join(n.leaseDir(env.LeaseID), "files", fileID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", proto.NewError(proto.INTERNAL, "lease dir: "+err.Error())
	}
	path := filepath.Join(dir, name)
	// 同租约同文件已存在（节点重启后缓存为空）：内容哈希相同才复用。
	if cached, err := os.Open(path); err == nil {
		cachedHash := sha256.New()
		_, hashErr := io.Copy(cachedHash, cached)
		closeErr := cached.Close()
		if hashErr != nil {
			return "", proto.NewError(proto.INTERNAL, "hash cached file: "+hashErr.Error())
		}
		if closeErr != nil {
			return "", proto.NewError(proto.INTERNAL, "close cached file: "+closeErr.Error())
		}
		if hex.EncodeToString(cachedHash.Sum(nil)) == expect {
			n.cacheFile(env.LeaseID, fileID, path)
			if executable {
				if err := os.Chmod(path, 0o755); err != nil {
					return "", proto.NewError(proto.INTERNAL, "chmod executable: "+err.Error())
				}
			}
			return path, nil
		}
	} else if !os.IsNotExist(err) {
		return "", proto.NewError(proto.INTERNAL, "open cached file: "+err.Error())
	}
	f, err := os.Create(path)
	if err != nil {
		return "", proto.NewError(proto.INTERNAL, "create file: "+err.Error())
	}
	var ferr error
	defer func() {
		if ferr != nil {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	h := sha256.New()
	buf := make([]byte, n.fetchBuf)
	for {
		nr, rerr := resp.Body.Read(buf)
		if nr > 0 {
			// 拉取中回收开始：中止下载，上游不启动（反例 25）
			if _, ok := env.n.lookupLease(env.LeaseID); !ok {
				ferr = proto.NewError(proto.LEASE_EXPIRED, "lease released during fetch")
				return "", ferr
			}
			if _, werr := f.Write(buf[:nr]); werr != nil {
				ferr = proto.NewError(proto.INTERNAL, "write file: "+werr.Error())
				return "", ferr
			}
			_, _ = h.Write(buf[:nr])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			ferr = proto.NewError(proto.INTERNAL, "read body: "+rerr.Error())
			return "", ferr
		}
	}
	if err := f.Close(); err != nil {
		ferr = err
		return "", proto.NewError(proto.INTERNAL, "close file: "+err.Error())
	}
	if executable {
		if err := os.Chmod(path, 0o755); err != nil {
			ferr = err
			return "", proto.NewError(proto.INTERNAL, "chmod executable: "+err.Error())
		}
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != expect {
		ferr = proto.NewError(proto.FILE_HASH_MISMATCH, "fetched file hash mismatch")
		return "", ferr
	}
	if resp.Header.Get("X-ARU-Executable") == "1" {
		// Windows 没有执行位，chmod 失败不影响文件可用性
		_ = os.Chmod(path, 0o755)
	}
	n.cacheFile(env.LeaseID, fileID, path)
	proto.Log(env.CallID, env.LeaseID, env.Device, "fetched file size="+fmt.Sprint(n.fileSize(path))+" sha="+got[:12])
	return path, nil
}

func (n *Node) fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return fi.Size()
}

// uploadArtifact 把工具写出的产物文件回传网关，返回文件 ID。
// 回传失败（存储满、磁盘、网络）由调用方转 PARTIAL。
func (n *Node) uploadArtifact(env *callEnv, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", proto.NewError(proto.INTERNAL, "open artifact: "+err.Error())
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", proto.NewError(proto.INTERNAL, "stat artifact: "+err.Error())
	}
	name := filepath.Base(path)
	if !proto.ValidFileName(name) {
		return "", proto.NewError(proto.INVALID_FILE_NAME, "artifact name invalid: "+name)
	}
	q := url.Values{}
	q.Set("lease", env.LeaseID)
	q.Set("resource", env.Resource)
	q.Set("name", name)
	ctx, cancel := context.WithTimeout(context.Background(), n.fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.gatewayAPI("/v1/node/files?"+q.Encode()), f)
	if err != nil {
		return "", err
	}
	// *os.File 不会推导 Content-Length（会走 chunked 被网关拒绝），显式声明
	req.ContentLength = fi.Size()
	req.Header.Set("Authorization", "Bearer "+n.cfg.Token)
	resp, err := n.httpClient.Do(req)
	if err != nil {
		return "", proto.NewError(proto.INTERNAL, "upload artifact: "+err.Error())
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fileHTTPError(resp.StatusCode, body)
	}
	var out proto.FilePutResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", proto.NewError(proto.INTERNAL, "upload artifact response: "+err.Error())
	}
	return out.FileID, nil
}

// uploadLargeResult 把超过 64 KiB 的结果上传网关文件存储（单独 HTTP 流式请求，
// 不占 WebSocket），返回 {"result_file":"<id>"} 引用。
func (n *Node) uploadLargeResult(env *callEnv, result []byte) (json.RawMessage, error) {
	q := url.Values{}
	q.Set("call_id", env.CallID)
	q.Set("resource", env.Resource)
	ctx, cancel := context.WithTimeout(context.Background(), n.fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.gatewayAPI("/v1/node/results?"+q.Encode()), bytes.NewReader(result))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+n.cfg.Token)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := n.httpClient.Do(req)
	if err != nil {
		return nil, proto.NewError(proto.INTERNAL, "upload result: "+err.Error())
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode != http.StatusOK {
		return nil, fileHTTPError(resp.StatusCode, body)
	}
	var out proto.FilePutResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, proto.NewError(proto.INTERNAL, "upload result response: "+err.Error())
	}
	ref, err := json.Marshal(map[string]string{"result_file": out.FileID})
	if err != nil {
		return nil, err
	}
	return ref, nil
}
