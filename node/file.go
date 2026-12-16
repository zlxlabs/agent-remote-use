package node

import (
	"bytes"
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
	"strings"
	"time"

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

type cachedFile struct {
	path   string
	sha256 string
}

// cacheHashWake 只用于把阻塞读唤醒来观察取消，不是失败后的重试。
const cacheHashWake = 50 * time.Millisecond

// hashCachedFile 按块计算已打开文件的 SHA-256，每块之前查看 ctx。
// 管道支持截止时间：短截止让阻塞读返回，取消因此不必另起协程。
// 普通文件不支持截止时间，读完一块就查看 ctx。
func hashCachedFile(ctx context.Context, f *os.File, bufSize int) (string, error) {
	pollable := f.SetReadDeadline(time.Now().Add(time.Hour)) == nil
	if pollable {
		if err := f.SetReadDeadline(time.Time{}); err != nil {
			return "", err
		}
	}
	buf := make([]byte, bufSize)
	h := sha256.New()
	for {
		if cause := callContextError(ctx); cause != nil {
			return "", cause
		}
		if pollable {
			if err := f.SetReadDeadline(time.Now().Add(cacheHashWake)); err != nil {
				return "", err
			}
		}
		nr, err := f.Read(buf)
		if nr > 0 {
			_, _ = h.Write(buf[:nr])
		}
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil && !(pollable && errors.Is(err, os.ErrDeadlineExceeded)) {
			return "", err
		}
	}
}

type fileFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	path    string
	err     error
}

func (n *Node) cacheFile(leaseID, fileID, path, hash string) {
	m := n.fileCache[leaseID]
	if m == nil {
		m = make(map[string]*cachedFile)
		n.fileCache[leaseID] = m
	}
	m[fileID] = &cachedFile{path: path, sha256: hash}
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

// fetchInputFile 按租约和文件合并下载。请求属于所有等待者，而非首个调用。
func (n *Node) fetchInputFile(env *callEnv, fileID string) (string, error) {
	ctx := env.callCtx()
	key := env.LeaseID + "\x00" + fileID
	for {
		if cause := callContextError(ctx); cause != nil {
			return "", cause
		}
		if _, ok := n.lookupLease(env.LeaseID); !ok {
			return "", proto.NewError(proto.LEASE_EXPIRED, "lease released before fetch")
		}
		n.fileMu.Lock()
		entry := n.fileCache[env.LeaseID][fileID]
		n.fileMu.Unlock()
		var matches bool
		if entry != nil {
			f, err := os.Open(entry.path)
			if err == nil {
				sum, hashErr := hashCachedFile(ctx, f, n.fetchBuf)
				closeErr := f.Close()
				if hashErr != nil {
					if cause := callContextError(ctx); cause != nil {
						return "", cause
					}
					return "", proto.NewError(proto.INTERNAL, "hash cached file: "+hashErr.Error())
				}
				if closeErr != nil {
					return "", proto.NewError(proto.INTERNAL, "hash cached file: "+closeErr.Error())
				}
				matches = sum == entry.sha256
			} else if !os.IsNotExist(err) {
				return "", proto.NewError(proto.INTERNAL, "open cached file: "+err.Error())
			}
		}
		if cause := callContextError(ctx); cause != nil {
			return "", cause
		}
		if _, ok := n.lookupLease(env.LeaseID); !ok {
			return "", proto.NewError(proto.LEASE_EXPIRED, "lease released before fetch")
		}
		n.fileMu.Lock()
		if n.fileCache[env.LeaseID][fileID] != entry {
			n.fileMu.Unlock()
			continue
		}
		var expectedHash string
		if entry != nil {
			if matches {
				n.fileMu.Unlock()
				return entry.path, nil
			}
			proto.Log(env.CallID, env.LeaseID, env.Device, "input-file-cache-mismatch")
			expectedHash = entry.sha256
		}
		flight := n.fileInFlight[key]
		if flight != nil && flight.waiters == 0 {
			// 最后一位已取消，先等它清掉半写的文件，再允许本调用发起下载。
			n.fileMu.Unlock()
			select {
			case <-flight.done:
				continue
			case <-ctx.Done():
				return "", callContextError(ctx)
			}
		}
		if flight == nil {
			sharedCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			flight = &fileFlight{done: make(chan struct{}), cancel: cancel}
			n.fileInFlight[key] = flight
			go n.runFileFlight(sharedCtx, env, fileID, key, expectedHash, flight)
		}
		flight.waiters++
		n.fileMu.Unlock()

		select {
		case <-flight.done:
		case <-ctx.Done():
		}
		n.fileMu.Lock()
		flight.waiters--
		last := flight.waiters == 0
		if last {
			flight.cancel()
		}
		n.fileMu.Unlock()
		if last {
			// 最后一个调用在下载收尾前保持在途，回收不能抢先删目录。
			<-flight.done
		}
		if cause := callContextError(ctx); cause != nil {
			return "", cause
		}
		return flight.path, flight.err
	}
}

func (n *Node) runFileFlight(ctx context.Context, env *callEnv, fileID, key, expectedHash string, flight *fileFlight) {
	path, hash, err := n.downloadInputFile(ctx, env, fileID, expectedHash)
	n.fileMu.Lock()
	defer n.fileMu.Unlock()
	if err == nil {
		n.cacheFile(env.LeaseID, fileID, path, hash)
	}
	flight.path, flight.err = path, err
	delete(n.fileInFlight, key)
	close(flight.done)
}

// downloadInputFile 执行单次网络下载，不持有节点文件状态锁。
func (n *Node) downloadInputFile(parent context.Context, env *callEnv, fileID, expectedHash string) (string, string, error) {
	ctx, cancel := context.WithTimeout(parent, n.fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.gatewayAPI("/v1/node/files/"+url.PathEscape(fileID)), nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+n.cfg.Token)
	resp, err := n.httpClient.Do(req)
	if err != nil {
		return "", "", proto.NewError(proto.INTERNAL, "fetch file: "+err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return "", "", fileHTTPError(resp.StatusCode, body)
	}
	name, err := url.QueryUnescape(resp.Header.Get("X-ARU-File-Name"))
	if err != nil || !proto.ValidFileName(name) {
		return "", "", proto.NewError(proto.INVALID_FILE_NAME, "gateway sent invalid file name")
	}
	expect := resp.Header.Get("X-ARU-SHA256")
	if expectedHash != "" && expect != expectedHash {
		return "", "", proto.NewError(proto.FILE_HASH_MISMATCH, "gateway file hash changed")
	}
	// --executable 上传的文件保留执行位（设计文件通道：需要执行位时加
	// --executable），exec 适配器直接以该路径作 argv[0] 启动。
	executable := resp.Header.Get("X-ARU-Executable") == "1"
	dir := filepath.Join(n.leaseDir(env.LeaseID), "files", fileID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", proto.NewError(proto.INTERNAL, "lease dir: "+err.Error())
	}
	path := filepath.Join(dir, name)
	// 同租约同文件已存在（节点重启后缓存为空）：内容哈希相同才复用。
	if cached, err := os.Open(path); err == nil {
		sum, hashErr := hashCachedFile(ctx, cached, n.fetchBuf)
		closeErr := cached.Close()
		if hashErr != nil {
			if cause := callContextError(ctx); cause != nil {
				return "", "", cause
			}
			return "", "", proto.NewError(proto.INTERNAL, "hash cached file: "+hashErr.Error())
		}
		if closeErr != nil {
			return "", "", proto.NewError(proto.INTERNAL, "close cached file: "+closeErr.Error())
		}
		if sum == expect {
			if executable {
				if err := os.Chmod(path, 0o755); err != nil {
					return "", "", proto.NewError(proto.INTERNAL, "chmod executable: "+err.Error())
				}
			}
			return path, expect, nil
		}
	} else if !os.IsNotExist(err) {
		return "", "", proto.NewError(proto.INTERNAL, "open cached file: "+err.Error())
	}
	f, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", "", proto.NewError(proto.INTERNAL, "create file: "+err.Error())
	}
	tmpPath := f.Name()
	defer os.Remove(tmpPath)
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, n.fetchBuf)
	for {
		nr, rerr := resp.Body.Read(buf)
		if nr > 0 {
			// 拉取中回收开始：中止下载，上游不启动（反例 25）
			if _, ok := env.n.lookupLease(env.LeaseID); !ok {
				return "", "", proto.NewError(proto.LEASE_EXPIRED, "lease released during fetch")
			}
			if _, werr := f.Write(buf[:nr]); werr != nil {
				return "", "", proto.NewError(proto.INTERNAL, "write file: "+werr.Error())
			}
			_, _ = h.Write(buf[:nr])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", "", proto.NewError(proto.INTERNAL, "read body: "+rerr.Error())
		}
	}
	if err := f.Close(); err != nil {
		return "", "", proto.NewError(proto.INTERNAL, "close file: "+err.Error())
	}
	if executable {
		if err := os.Chmod(tmpPath, 0o755); err != nil {
			return "", "", proto.NewError(proto.INTERNAL, "chmod executable: "+err.Error())
		}
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != expect {
		return "", "", proto.NewError(proto.FILE_HASH_MISMATCH, "fetched file hash mismatch")
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", "", proto.NewError(proto.INTERNAL, "replace file: "+err.Error())
	}
	proto.Log(env.CallID, env.LeaseID, env.Device, "fetched file size="+fmt.Sprint(n.fileSize(path))+" sha="+got[:12])
	return path, expect, nil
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
	q.Set("dispatch_id", env.DispatchID)
	q.Set("name", name)
	ctx, cancel := context.WithTimeout(env.callCtx(), n.fetchTimeout)
	defer cancel()
	h := sha256.New()
	var bodyReader io.Reader = http.NoBody
	if fi.Size() == 0 {
		// stat 为 0 不代表没有内容（正在写入的文件、procfs）。读到 EOF 才是空文件。
		var probe [1]byte
		nread, rerr := f.Read(probe[:])
		if nread > 0 {
			return "", proto.NewError(proto.INTERNAL, "artifact-size-mismatch")
		}
		if rerr != io.EOF {
			if rerr == nil {
				rerr = io.ErrUnexpectedEOF
			}
			return "", proto.NewError(proto.INTERNAL, "read artifact: "+rerr.Error())
		}
	} else {
		bodyReader = io.TeeReader(f, h)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.gatewayAPI("/v1/node/files?"+q.Encode()), bodyReader)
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
	if out.SHA256 != hex.EncodeToString(h.Sum(nil)) || out.Size != fi.Size() {
		return "", proto.NewError(proto.FILE_HASH_MISMATCH, "uploaded artifact hash or size mismatch")
	}
	return out.FileID, nil
}

// uploadLargeResult 把超过 64 KiB 的结果上传网关文件存储（单独 HTTP 流式请求，
// 不占 WebSocket），返回 {"result_file":"<id>"} 引用。
func (n *Node) uploadLargeResult(env *callEnv, result []byte) (json.RawMessage, error) {
	q := url.Values{}
	q.Set("dispatch_id", env.DispatchID)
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
	sum := sha256.Sum256(result)
	if out.SHA256 != hex.EncodeToString(sum[:]) || out.Size != int64(len(result)) {
		return nil, proto.NewError(proto.FILE_HASH_MISMATCH, "uploaded result hash or size mismatch")
	}
	ref, err := json.Marshal(map[string]string{"result_file": out.FileID})
	if err != nil {
		return nil, err
	}
	return ref, nil
}
