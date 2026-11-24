// Package fs 实现宿主机文件系统伴随资源的安全读写动作。
package fs

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	defaultListLimit = 200
	maxListLimit     = 1000
	defaultPullLimit = int64(2 << 30)
	defaultStableMS  = int64(500)
	defaultWaitSecs  = int64(30)
	maxWaitSecs      = int64(600)
)

type Adapter struct{}

// NoSessionCleanupReason 声明该适配器无租约会话资源需要清理。
func (*Adapter) NoSessionCleanupReason() string { return "fs adapter is stateless" }

// Invoke 执行 fs 动作。params 是节点注入的 Internal JSON 信封，而非裸调用方参数。
func (*Adapter) Invoke(tool string, params []byte) ([]byte, error) {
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
			out, err = statPath(p.Path, in.Roots)
		}
	case "list":
		var p fsdecl.ListParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = listPath(p, in.Roots)
		}
	case "pull":
		var p fsdecl.PullParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = pullFile(p, &in)
		}
	case "push":
		var p fsdecl.PushParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = pushFile(p, in.Roots, in.DataDir)
		}
	case "wait":
		var p fsdecl.WaitParams
		if err = decodeAction(in.Params, &p); err == nil {
			out, err = waitFiles(p, in.Roots)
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

func enforceRoots(path string, roots []string) error {
	if len(roots) == 0 {
		return nil
	}
	for _, root := range roots {
		if root == "" || !filepath.IsAbs(root) {
			return proto.NewError(proto.BAD_REQUEST, "fs roots must be absolute")
		}
		resolved, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			return pathError(err)
		}
		if within(filepath.Clean(resolved), path) {
			return nil
		}
	}
	return proto.NewError(proto.BAD_REQUEST, "fs path is outside allowed roots")
}

func validatedPath(path string, roots []string) (string, string, error) {
	clean, resolved, err := canonicalPath(path)
	if err != nil {
		return "", "", err
	}
	if err := enforceRoots(resolved, roots); err != nil {
		return "", "", err
	}
	return clean, resolved, nil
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

func versionForPath(path string, info os.FileInfo) (string, error) {
	if !info.Mode().IsRegular() {
		return fileVersion(info), nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	before, err := f.Stat()
	if err != nil {
		return "", errors.Join(err, f.Close())
	}
	if !before.Mode().IsRegular() {
		return "", errors.Join(proto.NewError(proto.CONFLICT, "file type changed while computing version"), f.Close())
	}
	digest := sha256.New()
	read, readErr := io.Copy(digest, f)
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

func statPath(path string, roots []string) (fsdecl.StatResult, error) {
	clean, resolved, err := validatedPath(path, roots)
	if err != nil {
		return fsdecl.StatResult{}, err
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return fsdecl.StatResult{}, pathError(err)
	}
	version, err := versionForPath(clean, info)
	if err != nil {
		return fsdecl.StatResult{}, err
	}
	return fsdecl.StatResult{
		Type: fileType(info.Mode()), Size: info.Size(), Mtime: info.ModTime().Format(time.RFC3339Nano),
		ResolvedPath: resolved, Version: version,
	}, nil
}

func listPath(p fsdecl.ListParams, roots []string) (fsdecl.ListResult, error) {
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
	_, resolved, err := validatedPath(p.Path, roots)
	if err != nil {
		return fsdecl.ListResult{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fsdecl.ListResult{}, pathError(err)
	}
	if !info.IsDir() {
		return fsdecl.ListResult{}, proto.NewError(proto.BAD_REQUEST, "list path must be a directory")
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		return fsdecl.ListResult{}, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	matched := make([]fsdecl.ListEntry, 0, len(entries))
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
		entryPath := filepath.Join(resolved, entry.Name())
		_, entryResolved, err := validatedPath(entryPath, roots)
		if err != nil {
			return fsdecl.ListResult{}, err
		}
		entryInfo, err := entry.Info()
		if err != nil {
			return fsdecl.ListResult{}, err
		}
		version, err := versionForPath(entryResolved, entryInfo)
		if err != nil {
			return fsdecl.ListResult{}, err
		}
		matched = append(matched, fsdecl.ListEntry{
			Name: entry.Name(), Type: fileType(entryInfo.Mode()), Size: entryInfo.Size(),
			Mtime: entryInfo.ModTime().Format(time.RFC3339Nano), ResolvedPath: entryResolved,
			Version: version,
		})
	}
	end := limit
	if end > len(matched) {
		end = len(matched)
	}
	result := fsdecl.ListResult{Entries: matched[:end]}
	if end > 0 && end < len(matched) {
		result.NextCursor = matched[end-1].Name
	}
	return result, nil
}

func pullFile(p fsdecl.PullParams, in *fsdecl.Internal) (result fsdecl.PullResult, retErr error) {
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
	_, resolved, err := validatedPath(p.Path, in.Roots)
	if err != nil {
		return fsdecl.PullResult{}, err
	}
	source, err := os.Open(resolved)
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
	written, copyErr := io.Copy(io.MultiWriter(dest, digest), io.LimitReader(source, before.Size()))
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
	changed := pullSourceChanged(before, after, written)
	preserve = true
	return fsdecl.PullResult{
		File: outPath, Name: filepath.Base(resolved), Size: written,
		SHA256: hex.EncodeToString(digest.Sum(nil)), SourceChanged: changed,
	}, nil
}

func pullSourceChanged(before, after os.FileInfo, written int64) bool {
	return written != before.Size() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime())
}

func pushFile(p fsdecl.PushParams, roots []string, dataDir string) (result fsdecl.PushResult, retErr error) {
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
	_, target, err := validatedPath(p.Path, roots)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	if dataDir != "" {
		_, canonicalData, err := canonicalPath(dataDir)
		if err != nil {
			return fsdecl.PushResult{}, err
		}
		if within(canonicalData, target) {
			return fsdecl.PushResult{}, proto.NewError(proto.BAD_REQUEST, "push target is inside ARU DataDir")
		}
	}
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
	if mode == "fail" {
		return pushExclusive(source, sourceInfo, target)
	}
	var current os.FileInfo
	current, err = os.Stat(target)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fsdecl.PushResult{}, err
	}
	existedAtCheck := err == nil
	if err == nil {
		if !current.Mode().IsRegular() {
			return fsdecl.PushResult{}, proto.NewError(proto.BAD_REQUEST, "push target must be a regular file")
		}
		currentVersion, err := versionForPath(target, current)
		if err != nil {
			return fsdecl.PushResult{}, err
		}
		if p.ExpectedVersion == "" || p.ExpectedVersion != currentVersion {
			return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push expected_version does not match current target")
		}
	}
	if current == nil && p.ExpectedVersion != "" {
		return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push expected_version supplied for a missing target")
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".aru-fs-push-*")
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	tmpPath := tmp.Name()
	keep := false
	tmpClosed := false
	defer func() {
		if !keep {
			if err := os.Remove(tmpPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				retErr = errors.Join(retErr, err)
			}
		}
	}()
	defer func() {
		if !tmpClosed {
			if err := tmp.Close(); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
	}()
	copyHash := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, copyHash), source)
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
	verified, err := io.Copy(verifyHash, tmp)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	if verified != written || !equalHash(copyHash.Sum(nil), verifyHash.Sum(nil)) {
		return fsdecl.PushResult{}, proto.NewError(proto.FILE_HASH_MISMATCH, "push temporary file verification failed")
	}
	closeErr := tmp.Close()
	tmpClosed = true
	if closeErr != nil {
		return fsdecl.PushResult{}, closeErr
	}
	currentNow, statErr := os.Stat(target)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fsdecl.PushResult{}, statErr
	}
	if statErr == nil {
		if !currentNow.Mode().IsRegular() {
			return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push target changed before replacement")
		}
		currentVersion, err := versionForPath(target, currentNow)
		if err != nil {
			return fsdecl.PushResult{}, err
		}
		if !existedAtCheck || currentVersion != p.ExpectedVersion {
			return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push target changed before replacement")
		}
	} else if existedAtCheck {
		return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push target disappeared before replacement")
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fsdecl.PushResult{}, err
	}
	keep = true
	info, err := os.Stat(target)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	version, err := versionForPath(target, info)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	return fsdecl.PushResult{
		Path: target, Size: written, SHA256: hex.EncodeToString(copyHash.Sum(nil)), Version: version,
	}, nil
}

func pushExclusive(source *os.File, sourceInfo os.FileInfo, target string) (result fsdecl.PushResult, retErr error) {
	dest, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return fsdecl.PushResult{}, proto.NewError(proto.CONFLICT, "push target already exists")
		}
		return fsdecl.PushResult{}, err
	}
	keep := false
	destClosed := false
	defer func() {
		if !keep {
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				retErr = errors.Join(retErr, err)
			}
		}
	}()
	defer func() {
		if !destClosed {
			if err := dest.Close(); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
	}()
	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(dest, digest), source)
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
	if err := dest.Sync(); err != nil {
		return fsdecl.PushResult{}, err
	}
	closeErr := dest.Close()
	destClosed = true
	if closeErr != nil {
		return fsdecl.PushResult{}, closeErr
	}
	info, err := os.Stat(target)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	version, err := versionForPath(target, info)
	if err != nil {
		return fsdecl.PushResult{}, err
	}
	if version != "sha256:"+hex.EncodeToString(digest.Sum(nil)) {
		return fsdecl.PushResult{}, proto.NewError(proto.FILE_HASH_MISMATCH, "push target verification failed")
	}
	keep = true
	return fsdecl.PushResult{Path: target, Size: written, SHA256: hex.EncodeToString(digest.Sum(nil)), Version: version}, nil
}

func equalHash(a, b []byte) bool { return bytes.Equal(a, b) }

type fileCursor struct {
	Mtime int64  `json:"mtime"`
	Name  string `json:"name"`
}

func encodeCursor(c fileCursor) string {
	return strconv.FormatInt(c.Mtime, 10) + ":" + base64.RawURLEncoding.EncodeToString([]byte(c.Name))
}

func decodeCursor(value string) (fileCursor, error) {
	if value == "" {
		return fileCursor{}, nil
	}
	mtimeText, nameText, ok := strings.Cut(value, ":")
	if !ok {
		return fileCursor{}, proto.NewError(proto.BAD_REQUEST, "invalid wait cursor")
	}
	mtime, err := strconv.ParseInt(mtimeText, 10, 64)
	if err != nil {
		return fileCursor{}, proto.NewError(proto.BAD_REQUEST, "invalid wait cursor")
	}
	name, err := base64.RawURLEncoding.DecodeString(nameText)
	if err != nil || len(name) == 0 {
		return fileCursor{}, proto.NewError(proto.BAD_REQUEST, "invalid wait cursor")
	}
	return fileCursor{Mtime: mtime, Name: string(name)}, nil
}

func cursorAfter(a, b fileCursor) bool {
	if a.Mtime != b.Mtime {
		return a.Mtime > b.Mtime
	}
	return a.Name > b.Name
}

func waitFiles(p fsdecl.WaitParams, roots []string) (fsdecl.WaitResult, error) {
	if p.Dir == "" {
		return fsdecl.WaitResult{}, proto.NewError(proto.BAD_REQUEST, "wait requires dir")
	}
	pattern := p.Glob
	if pattern == "" {
		pattern = "*"
	}
	if _, err := filepath.Match(pattern, ""); err != nil {
		return fsdecl.WaitResult{}, proto.NewError(proto.BAD_REQUEST, "invalid wait glob: "+err.Error())
	}
	after, err := decodeCursor(p.AfterCursor)
	if err != nil {
		return fsdecl.WaitResult{}, err
	}
	stableMS := p.StableMS
	if stableMS == 0 {
		stableMS = defaultStableMS
	}
	timeoutSeconds := p.TimeoutSeconds
	if timeoutSeconds == 0 {
		timeoutSeconds = defaultWaitSecs
	}
	if stableMS < 1 || timeoutSeconds < 1 || timeoutSeconds > maxWaitSecs || stableMS > int64((1<<63-1)/int64(time.Millisecond)) {
		return fsdecl.WaitResult{}, proto.NewError(proto.BAD_REQUEST, "stable_ms must be a positive duration and timeout_seconds must be between 1 and 600")
	}
	_, directory, err := validatedPath(p.Dir, roots)
	if err != nil {
		return fsdecl.WaitResult{}, err
	}
	info, err := os.Stat(directory)
	if err != nil {
		return fsdecl.WaitResult{}, pathError(err)
	}
	if !info.IsDir() {
		return fsdecl.WaitResult{}, proto.NewError(proto.BAD_REQUEST, "wait dir must be a directory")
	}
	interval := time.Duration(stableMS) * time.Millisecond
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	previous := make(map[string]os.FileInfo)
	for {
		entries, err := os.ReadDir(directory)
		if err != nil {
			return fsdecl.WaitResult{}, err
		}
		current := make(map[string]os.FileInfo)
		var candidates []fsdecl.WaitCandidate
		latestStable := fileCursor{}
		for _, entry := range entries {
			matched, err := filepath.Match(pattern, entry.Name())
			if err != nil {
				return fsdecl.WaitResult{}, proto.NewError(proto.BAD_REQUEST, "invalid wait glob: "+err.Error())
			}
			if !matched {
				continue
			}
			path := filepath.Join(directory, entry.Name())
			entryInfo, err := entry.Info()
			if err != nil {
				return fsdecl.WaitResult{}, err
			}
			if !entryInfo.Mode().IsRegular() {
				continue
			}
			cursor := fileCursor{Mtime: entryInfo.ModTime().UnixNano(), Name: entry.Name()}
			current[entry.Name()] = entryInfo
			if after.Name != "" && !cursorAfter(cursor, after) {
				continue
			}
			prior, ok := previous[entry.Name()]
			if ok && prior.Size() == entryInfo.Size() && prior.ModTime().Equal(entryInfo.ModTime()) {
				_, resolved, err := validatedPath(path, roots)
				if err != nil {
					return fsdecl.WaitResult{}, err
				}
				version, err := versionForPath(resolved, entryInfo)
				if err != nil {
					return fsdecl.WaitResult{}, err
				}
				candidates = append(candidates, fsdecl.WaitCandidate{
					Name: entry.Name(), Path: resolved, Size: entryInfo.Size(),
					Mtime: entryInfo.ModTime().Format(time.RFC3339Nano), Version: version,
				})
				if latestStable.Name == "" || cursorAfter(cursor, latestStable) {
					latestStable = cursor
				}
			}
		}
		if len(candidates) > 0 {
			sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name < candidates[j].Name })
			return fsdecl.WaitResult{Candidates: candidates, Cursor: encodeCursor(latestStable)}, nil
		}
		now := time.Now()
		if !now.Before(deadline) {
			return fsdecl.WaitResult{Candidates: []fsdecl.WaitCandidate{}, Cursor: p.AfterCursor}, nil
		}
		previous = current
		remaining := time.Until(deadline)
		if remaining < interval {
			time.Sleep(remaining)
			return fsdecl.WaitResult{Candidates: []fsdecl.WaitCandidate{}, Cursor: p.AfterCursor}, nil
		}
		time.Sleep(interval)
	}
}
