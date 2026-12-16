// Package fs 实现宿主机文件系统伴随资源的安全读写动作。
package fs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	defaultListLimit = 200
	maxListLimit     = 1000
	defaultPullLimit = int64(2 << 30)
)

// fsPushModeGate lets tests inspect the staging handle at publication boundaries.
var fsPushModeGate func(string, *os.File)

type targetLock struct {
	held chan struct{}
	refs int
}

type Adapter struct {
	targetLocksMu sync.Mutex
	targetLocks   map[string]*targetLock
}

// lockTarget serializes writes for a cleaned canonical target within this node
// process's Adapter instance; it does not coordinate other processes.
func (a *Adapter) lockTarget(ctx context.Context, target string) (func(), error) {
	key := filepath.Clean(target)
	a.targetLocksMu.Lock()
	if a.targetLocks == nil {
		a.targetLocks = make(map[string]*targetLock)
	}
	lock := a.targetLocks[key]
	if lock == nil {
		lock = &targetLock{held: make(chan struct{}, 1)}
		a.targetLocks[key] = lock
	}
	lock.refs++
	a.targetLocksMu.Unlock()

	unref := func() {
		a.targetLocksMu.Lock()
		defer a.targetLocksMu.Unlock()
		lock.refs--
		if lock.refs == 0 {
			delete(a.targetLocks, key)
		}
	}
	select {
	case <-ctx.Done():
		unref()
		return nil, context.Cause(ctx)
	case lock.held <- struct{}{}:
		return func() {
			<-lock.held
			unref()
		}, nil
	}
}

// NoSessionCleanupReason 声明该适配器无租约会话资源需要清理。
func (*Adapter) NoSessionCleanupReason() string { return "fs adapter is stateless" }

// Invoke 执行 fs 动作。params 是节点注入的 Internal JSON 信封，而非裸调用方参数。
func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	return a.InvokeContext(context.Background(), tool, params, func() error { return nil })
}

// InvokeContext executes an FS call. Push requires claimCommit to arbitrate with
// the caller's cancellation immediately before publication. A successful claim
// makes the publication attempt non-cancelable, not necessarily successful.
func (a *Adapter) InvokeContext(ctx context.Context, tool string, params []byte, claimCommit func() error) ([]byte, error) {
	if tool == "push" && claimCommit == nil {
		return nil, proto.NewError(proto.INTERNAL, "fs push requires commit arbitration")
	}
	var in fsdecl.Internal
	if err := decodeStrict(params, &in); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "fs params must be an internal JSON envelope: "+err.Error())
	}
	if in.LeaseDir == "" || in.LeaseID == "" || in.DispatchID == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "fs requires node-injected lease context")
	}
	if !filepath.IsAbs(in.LeaseDir) || in.DispatchID == "." || in.DispatchID == ".." || strings.ContainsAny(in.DispatchID, `/\\`) {
		return nil, proto.NewError(proto.BAD_REQUEST, "invalid fs output context")
	}
	if in.DataDir != "" && !filepath.IsAbs(in.DataDir) {
		return nil, proto.NewError(proto.BAD_REQUEST, "fs data_dir must be absolute")
	}

	var out any
	var err error
	switch tool {
	case "stat":
		var p fsdecl.StatParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = statPath(ctx, p.Path, &in)
		}
	case "list":
		var p fsdecl.ListParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = listPath(ctx, p, &in)
		}
	case "pull":
		var p fsdecl.PullParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = pullFile(ctx, p, &in)
		}
	case "push":
		var p fsdecl.PushParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = a.pushFile(ctx, p, &in, claimCommit)
		}
	case "wait":
		var p fsdecl.WaitParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = waitFiles(ctx, p, &in)
		}
	default:
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown fs tool")
	}
	if err != nil {
		return nil, err
	}
	result, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func decodeStrict(raw []byte, target any) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errors.New("JSON object required")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func decodeAction(raw []byte, target any) error {
	if err := decodeStrict(raw, target); err != nil {
		return proto.NewError(proto.BAD_REQUEST, "invalid fs action params: "+err.Error())
	}
	return nil
}

func canonicalPath(path string) (string, string, error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", "", proto.NewError(proto.BAD_REQUEST, "fs path must be absolute")
	}
	clean := filepath.Clean(path)
	candidate := clean
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return clean, filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", "", pathError(err)
		}
		if _, lstatErr := os.Lstat(candidate); lstatErr == nil || !errors.Is(lstatErr, os.ErrNotExist) {
			return "", "", pathError(err)
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return "", "", pathError(err)
		}
		missing = append(missing, filepath.Base(candidate))
		candidate = parent
	}
}

func pathError(err error) error {
	if err == nil {
		return nil
	}
	if proto.Is(err, proto.FS_ROOT_ESCAPE) {
		return err
	}
	mapped := mapRootEscape(err)
	if mapped != err {
		return mapped
	}
	if errors.Is(err, os.ErrNotExist) {
		return proto.NewError(proto.NOT_FOUND, "fs path does not exist")
	}
	return proto.NewError(proto.BAD_REQUEST, "fs path cannot be resolved: "+err.Error())
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func fileType(mode os.FileMode) string {
	switch {
	case mode.IsRegular():
		return "file"
	case mode.IsDir():
		return "dir"
	case mode&os.ModeSymlink != 0:
		return "symlink"
	default:
		return "other"
	}
}

func fileVersion(info os.FileInfo) string {
	return fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := context.Cause(r.ctx); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func versionForPath(ctx context.Context, b *boundPath, info os.FileInfo) (string, error) {
	return versionForPathChecked(ctx, b, info, false)
}

func versionForPathChecked(ctx context.Context, b *boundPath, info os.FileInfo, push bool) (string, error) {
	if !info.Mode().IsRegular() {
		return fileVersion(info), nil
	}
	f, err := b.open()
	if err != nil {
		return "", err
	}
	before, err := f.Stat()
	if err != nil {
		return "", errors.Join(err, f.Close())
	}
	if push {
		entry, err := b.lstat()
		if err != nil {
			return "", errors.Join(err, f.Close())
		}
		if entry.Mode()&os.ModeSymlink != 0 || !os.SameFile(entry, before) {
			return "", errors.Join(proto.NewError(proto.CONFLICT, "file changed before computing version"), f.Close())
		}
	}
	if !before.Mode().IsRegular() || !os.SameFile(info, before) {
		return "", errors.Join(proto.NewError(proto.CONFLICT, "file changed before computing version"), f.Close())
	}
	digest := sha256.New()
	read, readErr := io.Copy(digest, contextReader{ctx, f})
	after, statErr := f.Stat()
	closeErr := f.Close()
	if err := errors.Join(readErr, statErr, closeErr); err != nil {
		return "", err
	}
	if read != before.Size() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return "", proto.NewError(proto.CONFLICT, "file changed while computing version")
	}
	return "sha256:" + hex.EncodeToString(digest.Sum(nil)), nil
}

func statPath(ctx context.Context, path string, in *fsdecl.Internal) (result fsdecl.StatResult, err error) {
	b, err := bindReadPath(path, in)
	if err != nil {
		return fsdecl.StatResult{}, err
	}
	defer func() {
		if cerr := b.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()
	if b.root == nil {
		// stat 的版本哈希打开的是未解析最终链接的路径，与旧的 Lstat(clean) 一致。
		b.readPath = b.clean
	}
	info, err := b.lstat()
	if err != nil {
		return fsdecl.StatResult{}, pathError(err)
	}
	version, err := versionForPath(ctx, b, info)
	if err != nil {
		return fsdecl.StatResult{}, err
	}
	return fsdecl.StatResult{
		Type: fileType(info.Mode()), Size: info.Size(), Mtime: info.ModTime().Format(time.RFC3339Nano),
		ResolvedPath: b.resolved, Version: version,
	}, nil
}

func listPath(ctx context.Context, p fsdecl.ListParams, in *fsdecl.Internal) (result fsdecl.ListResult, err error) {
	if p.Path == "" {
		return fsdecl.ListResult{}, proto.NewError(proto.BAD_REQUEST, "list requires path")
	}
	limit := p.Limit
	if limit == 0 {
		limit = defaultListLimit
	}
	if limit < 1 || limit > maxListLimit {
		return fsdecl.ListResult{}, proto.NewError(proto.BAD_REQUEST, "list limit must be between 1 and 1000")
	}
	pattern := p.Glob
	if pattern != "" {
		if _, err := filepath.Match(pattern, ""); err != nil {
			return fsdecl.ListResult{}, proto.NewError(proto.BAD_REQUEST, "invalid list glob: "+err.Error())
		}
	}
	dir, err := bindReadPath(p.Path, in)
	if err != nil {
		return fsdecl.ListResult{}, err
	}
	defer func() {
		if cerr := dir.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()
	info, err := dir.stat()
	if err != nil {
		return fsdecl.ListResult{}, pathError(err)
	}
	if !info.IsDir() {
		return fsdecl.ListResult{}, proto.NewError(proto.BAD_REQUEST, "list path must be a directory")
	}
	entries, err := dir.readDir()
	if err != nil {
		return fsdecl.ListResult{}, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	matched := make([]fsdecl.ListEntry, 0, limit)
	hasMore := false
	for _, entry := range entries {
		if pattern != "" {
			ok, err := filepath.Match(pattern, entry.Name())
			if err != nil {
				return fsdecl.ListResult{}, proto.NewError(proto.BAD_REQUEST, "invalid list glob: "+err.Error())
			}
			if !ok {
				continue
			}
		}
		if p.Cursor != "" && entry.Name() <= p.Cursor {
			continue
		}
		if len(matched) == limit {
			hasMore = true
			break
		}
		// 只对即将返回的条目做映射。DirEntry.Info 会按路径重新 lstat，不能用。
		entryBound, err := bindReadPath(filepath.Join(dir.resolved, entry.Name()), in)
		if err != nil {
			unbound, ok, listErr := listUnboundLink(ctx, dir.child(entry.Name()), in)
			if listErr != nil {
				return fsdecl.ListResult{}, listErr
			}
			if !ok {
				return fsdecl.ListResult{}, err
			}
			matched = append(matched, unbound)
			continue
		}
		entryInfo, infoErr := entryBound.lstat()
		var version string
		var versionErr error
		if infoErr == nil {
			version, versionErr = versionForPath(ctx, entryBound, entryInfo)
		}
		closeErr := entryBound.Close()
		if err := errors.Join(infoErr, versionErr, closeErr); err != nil {
			return fsdecl.ListResult{}, err
		}
		matched = append(matched, fsdecl.ListEntry{
			Name: entry.Name(), Type: fileType(entryInfo.Mode()), Size: entryInfo.Size(),
			Mtime: entryInfo.ModTime().Format(time.RFC3339Nano), ResolvedPath: entryBound.resolved,
			Version: version,
		})
	}
	result = fsdecl.ListResult{Entries: matched}
	if hasMore {
		result.NextCursor = matched[len(matched)-1].Name
	}
	return result, nil
}

// listUnboundLink 把无法绑定的条目降级为「只列本体」：仅当条目自身是符号链接时降级，
// 不解引用目标、不读目标元数据，因此根外或悬空的链接不会让整张目录列表失败。
// 指向 DataDir 的链接仍按 DataDir 拒绝整表失败，保持该边界不放松。
func listUnboundLink(ctx context.Context, entry *boundPath, in *fsdecl.Internal) (fsdecl.ListEntry, bool, error) {
	info, err := entry.lstat()
	if err != nil {
		return fsdecl.ListEntry{}, false, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fsdecl.ListEntry{}, false, nil
	}
	if in.DataDir != "" {
		if target, resolveErr := filepath.EvalSymlinks(entry.resolved); resolveErr == nil {
			if _, dataErr := resolveDataDir(target, in.DataDir, in.LeaseDir); dataErr != nil {
				return fsdecl.ListEntry{}, false, nil
			}
		}
	}
	version, err := versionForPath(ctx, entry, info)
	if err != nil {
		return fsdecl.ListEntry{}, false, err
	}
	return fsdecl.ListEntry{
		Name: filepath.Base(entry.resolved), Type: fileType(info.Mode()), Size: info.Size(),
		Mtime: info.ModTime().Format(time.RFC3339Nano), ResolvedPath: entry.resolved, Version: version,
	}, true, nil
}

func pullFile(ctx context.Context, p fsdecl.PullParams, in *fsdecl.Internal) (result fsdecl.PullResult, retErr error) {
	if p.Path == "" {
		return fsdecl.PullResult{}, proto.NewError(proto.BAD_REQUEST, "pull requires path")
	}
	maxBytes := p.MaxBytes
	if maxBytes == 0 {
		maxBytes = defaultPullLimit
	}
	if maxBytes < 0 {
		return fsdecl.PullResult{}, proto.NewError(proto.BAD_REQUEST, "max_bytes must not be negative")
	}
	sourceBound, err := bindReadPath(p.Path, in)
	if err != nil {
		return fsdecl.PullResult{}, err
	}
	defer func() {
		if cerr := sourceBound.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	source, err := sourceBound.open()
	if err != nil {
		return fsdecl.PullResult{}, pathError(err)
	}
	defer func() {
		if err := source.Close(); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()
	before, err := source.Stat()
	if err != nil {
		return fsdecl.PullResult{}, err
	}
	if !before.Mode().IsRegular() {
		return fsdecl.PullResult{}, proto.NewError(proto.BAD_REQUEST, "pull only supports regular files")
	}
	if before.Size() > maxBytes {
		return fsdecl.PullResult{}, proto.NewError(proto.BAD_REQUEST, "pull file exceeds max_bytes")
	}
	if in.LeaseDir == "" || !filepath.IsAbs(in.LeaseDir) {
		return fsdecl.PullResult{}, proto.NewError(proto.BAD_REQUEST, "pull requires an absolute lease_dir")
	}
	outDir := filepath.Join(in.LeaseDir, "out", in.DispatchID)
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return fsdecl.PullResult{}, err
	}
	outPath := filepath.Join(outDir, "file")
	dest, err := os.OpenFile(outPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fsdecl.PullResult{}, err
	}
	preserve := false
	destClosed := false
	defer func() {
		if !destClosed {
			if err := dest.Close(); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
		if !preserve {
			if err := os.Remove(outPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				retErr = errors.Join(retErr, err)
			}
		}
	}()
	digest := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(dest, digest), contextReader{ctx, io.LimitReader(source, before.Size())})
	if copyErr != nil {
		return fsdecl.PullResult{}, copyErr
	}
	if err := dest.Sync(); err != nil {
		return fsdecl.PullResult{}, err
	}
	closeErr := dest.Close()
	destClosed = true
	if closeErr != nil {
		return fsdecl.PullResult{}, closeErr
	}
	after, err := source.Stat()
	if err != nil {
		return fsdecl.PullResult{}, err
	}
	if err := context.Cause(ctx); err != nil {
		return fsdecl.PullResult{}, err
	}
	changed := pullSourceChanged(before, after, written)
	preserve = true
	return fsdecl.PullResult{
		File: outPath, Name: filepath.Base(sourceBound.resolved), Size: written,
		SHA256: hex.EncodeToString(digest.Sum(nil)), SourceChanged: changed,
	}, nil
}

func pullSourceChanged(before, after os.FileInfo, written int64) bool {
	return written != before.Size() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime())
}

func (a *Adapter) pushFile(ctx context.Context, p fsdecl.PushParams, in *fsdecl.Internal, claimCommit func() error) (result fsdecl.PushResult, retErr error) {
	if p.Source == "" || p.Path == "" {
		return fsdecl.PushResult{}, proto.NewError(proto.BAD_REQUEST, "push requires source and path")
	}
	if !filepath.IsAbs(p.Source) {
		return fsdecl.PushResult{}, proto.NewError(proto.BAD_REQUEST, "push source must be an absolute node-local file path")
	}
	mode := p.IfExists
	if mode == "" {
		mode = "fail"
	}
	if mode != "fail" && mode != "replace" {
		return fsdecl.PushResult{}, proto.NewError(proto.BAD_REQUEST, "if_exists must be fail or replace")
	}
	target, err := bindPushPath(p.Path, in)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	defer func() {
		if cerr := target.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	unlockTarget, err := a.lockTarget(ctx, target.resolved)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	defer unlockTarget()
	source, err := os.Open(p.Source)
	if err != nil {
		return fsdecl.PushResult{}, pathError(err)
	}
	defer func() {
		if err := source.Close(); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()
	sourceInfo, err := source.Stat()
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	if !sourceInfo.Mode().IsRegular() {
		return fsdecl.PushResult{}, proto.NewError(proto.BAD_REQUEST, "push source must be a regular file")
	}
	if err := rejectPushSymlink(target); err != nil {
		return fsdecl.PushResult{}, err
	}
	if mode == "fail" {
		return stagePush(ctx, source, sourceInfo, target, false, in, claimCommit)
	}
	current, err := target.lstat()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fsdecl.PushResult{}, err
	}
	existedAtCheck := err == nil
	if existedAtCheck {
		if !current.Mode().IsRegular() {
			return fsdecl.PushResult{}, proto.NewError(proto.BAD_REQUEST, "push target must be a regular file")
		}
		currentVersion, err := versionForPathChecked(ctx, target, current, true)
		if err != nil {
			return fsdecl.PushResult{}, err
		}
		if p.ExpectedVersion == "" || p.ExpectedVersion != currentVersion {
			return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push expected_version does not match current target")
		}
	} else if p.ExpectedVersion != "" {
		return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push expected_version supplied for a missing target")
	}
	return stagePush(ctx, source, sourceInfo, target, true, in, func() error {
		currentNow, statErr := target.lstat()
		if statErr == nil {
			if !currentNow.Mode().IsRegular() {
				return proto.NewError(proto.CONFLICT, "push target changed before replacement")
			}
			version, err := versionForPathChecked(ctx, target, currentNow, true)
			if err != nil {
				return err
			}
			if !existedAtCheck || version != p.ExpectedVersion {
				return proto.NewError(proto.CONFLICT, "push target changed before replacement")
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		} else if existedAtCheck {
			return proto.NewError(proto.CONFLICT, "push target disappeared before replacement")
		}
		return claimCommit()
	})
}

func rejectPushSymlink(target *boundPath) error {
	info, err := target.lstat()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return proto.NewError(proto.BAD_REQUEST, "push-target-symlink: use the symlink's real target path")
	}
	return nil
}

// Both push modes stage, sync, and verify before claiming the publication slot.
func stagePush(ctx context.Context, source *os.File, sourceInfo os.FileInfo, target *boundPath, replace bool, in *fsdecl.Internal, claimCommit func() error) (result fsdecl.PushResult, retErr error) {
	tmpName, err := target.tempIOName()
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	tmp, err := target.openFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	tmpClosed, renamed, published := false, false, false
	defer func() {
		if renamed {
			return
		}
		if err := target.remove(tmpName); err != nil && !errors.Is(err, os.ErrNotExist) {
			if !published {
				retErr = errors.Join(retErr, err)
				return
			}
			// 目标已经发布：清理临时名失败只留诊断，不能把成功结果改写成失败。
			proto.Log(in.DispatchID, in.LeaseID, "", "fs push published but temporary name cleanup failed: "+err.Error())
		}
	}()
	defer func() {
		if !tmpClosed {
			if err := tmp.Close(); err != nil {
				if published {
					retErr = errors.Join(retErr, fmt.Errorf("push-close-failed: content already replaced; filesystem reported a close error; check with stat: %w", err))
				} else {
					retErr = errors.Join(retErr, err)
				}
			}
		}
	}()
	copyHash := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, copyHash), contextReader{ctx, source})
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	if written != sourceInfo.Size() {
		return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push source size changed while copying")
	}
	sourceAfter, err := source.Stat()
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	if sourceAfter.Size() != sourceInfo.Size() || !sourceAfter.ModTime().Equal(sourceInfo.ModTime()) {
		return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push source changed while copying")
	}
	if err := tmp.Sync(); err != nil {
		return fsdecl.PushResult{}, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return fsdecl.PushResult{}, err
	}
	verifyHash := sha256.New()
	verified, err := io.Copy(verifyHash, contextReader{ctx, tmp})
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	if verified != written || !equalHash(copyHash.Sum(nil), verifyHash.Sum(nil)) {
		return fsdecl.PushResult{}, proto.NewError(proto.FILE_HASH_MISMATCH, "push temporary file verification failed")
	}
	preserveMode := replace && runtime.GOOS != "windows"
	if preserveMode {
		if fsPushModeGate != nil {
			fsPushModeGate("precheck", tmp)
		}
		if err := tmp.Chmod(0o600); err != nil {
			return fsdecl.PushResult{}, err
		}
		if err := clearPushACL(tmp); err != nil {
			return fsdecl.PushResult{}, err
		}
	} else {
		closeErr := tmp.Close()
		tmpClosed = true
		if closeErr != nil {
			return fsdecl.PushResult{}, closeErr
		}
	}
	if err := claimCommit(); err != nil {
		return fsdecl.PushResult{}, err
	}
	if replace {
		var mode os.FileMode
		var acl []byte
		var exists bool
		if preserveMode {
			if fsPushModeGate != nil {
				fsPushModeGate("before-rename", tmp)
			}
			current, err := target.lstat()
			if err == nil {
				if !current.Mode().IsRegular() {
					return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push target changed before replacement")
				}
				file, err := target.open()
				if err != nil {
					return fsdecl.PushResult{}, err
				}
				info, statErr := file.Stat()
				if statErr != nil {
					file.Close()
					return fsdecl.PushResult{}, statErr
				}
				if !info.Mode().IsRegular() || !os.SameFile(current, info) {
					file.Close()
					return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push target changed before replacement")
				}
				acl, err = readPushACL(file)
				closeErr := file.Close()
				if err != nil {
					return fsdecl.PushResult{}, err
				}
				if closeErr != nil {
					return fsdecl.PushResult{}, closeErr
				}
				mode, exists = info.Mode().Perm(), true
			} else if !errors.Is(err, os.ErrNotExist) {
				return fsdecl.PushResult{}, err
			}
		}
		if err := target.rename(tmpName, target.ioName()); err != nil {
			return fsdecl.PushResult{}, err
		}
		renamed = true
		published = true
		firePushPublishedGate()
		if preserveMode && exists {
			if fsPushModeGate != nil {
				fsPushModeGate("published", tmp)
			}
			if err := writePushACL(tmp, acl); err != nil {
				return fsdecl.PushResult{}, fmt.Errorf("push-mode-preserve-failed: content already replaced; check current mode with stat: %w", err)
			}
			if err := tmp.Chmod(mode); err != nil {
				return fsdecl.PushResult{}, fmt.Errorf("push-mode-preserve-failed: content already replaced; check current mode with stat: %w", err)
			}
		}
	} else if err := publishExclusive(target, tmpName); err != nil {
		return fsdecl.PushResult{}, err
	} else {
		published = true
		firePushPublishedGate()
	}
	sum := hex.EncodeToString(copyHash.Sum(nil))
	return fsdecl.PushResult{Path: target.resolved, Size: written, SHA256: sum, Version: "sha256:" + sum}, nil
}

// Link publishes the verified file without replacing a name created by another
// writer. Unlike writing with O_EXCL, it never exposes a partial target.
func publishExclusive(target *boundPath, tmpName string) error {
	var err error
	if target.root == nil {
		err = os.Link(tmpName, target.ioName())
	} else {
		err = target.root.Link(tmpName, target.ioName())
	}
	if errors.Is(err, os.ErrExist) {
		return proto.NewError(proto.CONFLICT, "push target already exists")
	}
	return mapRootEscape(err)
}

func equalHash(a, b []byte) bool { return bytes.Equal(a, b) }
