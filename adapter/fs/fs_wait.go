package fs

import (
	"context"
	"encoding/base64"
	"errors"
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
	defaultStableMS = int64(500)
	defaultWaitSecs = int64(30)
	maxWaitSecs     = int64(600)
)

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

func waitFiles(ctx context.Context, p fsdecl.WaitParams, in *fsdecl.Internal) (result fsdecl.WaitResult, err error) {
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
	directory, err := bindReadPath(p.Dir, in)
	if err != nil {
		return fsdecl.WaitResult{}, err
	}
	defer func() {
		if cerr := directory.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()
	info, err := directory.stat()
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
		if err := context.Cause(ctx); err != nil {
			return fsdecl.WaitResult{}, err
		}
		entries, err := directory.readDir()
		if err != nil {
			return fsdecl.WaitResult{}, err
		}
		current := make(map[string]os.FileInfo)
		var candidates []fsdecl.WaitCandidate
		latestStable := fileCursor{}
		for _, entry := range entries {
			if err := context.Cause(ctx); err != nil {
				return fsdecl.WaitResult{}, err
			}
			matched, err := filepath.Match(pattern, entry.Name())
			if err != nil {
				return fsdecl.WaitResult{}, proto.NewError(proto.BAD_REQUEST, "invalid wait glob: "+err.Error())
			}
			if !matched {
				continue
			}
			if isPushTempName(entry.Name()) {
				// push 被强杀后遗留的暂存名不是用户产物，通配符不能把它当候选。
				continue
			}
			child := directory.child(entry.Name())
			entryInfo, err := child.lstat()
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
				if in.DataDir != "" {
					if err := child.guardRead(in.DataDir, in.LeaseDir); err != nil {
						return fsdecl.WaitResult{}, err
					}
				}
				version, err := versionForPath(ctx, child, entryInfo)
				if err != nil {
					return fsdecl.WaitResult{}, err
				}
				candidates = append(candidates, fsdecl.WaitCandidate{
					Name: entry.Name(), Path: child.resolved, Size: entryInfo.Size(),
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
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fsdecl.WaitResult{Candidates: []fsdecl.WaitCandidate{}, Cursor: p.AfterCursor}, nil
		}
		previous = current
		timer := time.NewTimer(min(remaining, interval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return fsdecl.WaitResult{}, context.Cause(ctx)
		case <-timer.C:
		}
		if remaining < interval {
			return fsdecl.WaitResult{Candidates: []fsdecl.WaitCandidate{}, Cursor: p.AfterCursor}, nil
		}
	}
}
