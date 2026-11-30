package fs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/zlxlabs/agent-remote-use/proto"
)

var fsOpenGate func()

type boundPath struct {
	root      *os.Root
	rel       string
	clean     string
	resolved  string
	lstatPath string
	readPath  string
	owns      bool
}

func bindPath(path string, roots []string) (*boundPath, error) {
	clean, resolved, err := canonicalPath(path)
	if err != nil {
		return nil, err
	}
	b := &boundPath{clean: clean, resolved: resolved, lstatPath: clean, readPath: resolved}
	if len(roots) == 0 {
		fireOpenGate()
		return b, nil
	}
	rootDir, rel, err := locateInRoot(clean, resolved, roots)
	if err != nil {
		return nil, err
	}
	b.rel = rel
	before, err := os.Lstat(rootDir)
	if err != nil {
		return nil, pathError(err)
	}
	fireOpenGate()
	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, pathError(err)
	}
	opened, err := r.Stat(".")
	if err != nil {
		r.Close()
		return nil, pathError(err)
	}
	if !os.SameFile(before, opened) {
		r.Close()
		return nil, proto.NewError(proto.FS_ROOT_ESCAPE, "fs root changed before open")
	}
	b.root = r
	b.owns = true
	return b, nil
}

func locateInRoot(clean, resolved string, roots []string) (string, string, error) {
	for _, root := range roots {
		if root == "" || !filepath.IsAbs(root) {
			return "", "", proto.NewError(proto.BAD_REQUEST, "fs roots must be absolute")
		}
		resolvedRoot, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			return "", "", pathError(err)
		}
		if !within(filepath.Clean(resolvedRoot), resolved) {
			continue
		}
		if rel, ok := lexicalInside(clean, root); ok {
			return resolvedRoot, rel, nil
		}
		if rel, ok := lexicalInside(clean, resolvedRoot); ok {
			return resolvedRoot, rel, nil
		}
		rel, err := filepath.Rel(resolvedRoot, resolved)
		if err != nil {
			return "", "", err
		}
		return resolvedRoot, rel, nil
	}
	return "", "", proto.NewError(proto.BAD_REQUEST, "fs path is outside allowed roots")
}

func lexicalInside(path, root string) (string, bool) {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return ".", true
	}
	prefix := root + string(filepath.Separator)
	if strings.HasPrefix(path, prefix) {
		return path[len(prefix):], true
	}
	return "", false
}

func fireOpenGate() {
	if fsOpenGate != nil {
		fsOpenGate()
	}
}

func (b *boundPath) Close() error {
	if b == nil || !b.owns || b.root == nil {
		return nil
	}
	err := b.root.Close()
	b.root = nil
	b.owns = false
	return err
}

func (b *boundPath) child(name string) *boundPath {
	resolved := filepath.Join(b.resolved, name)
	child := &boundPath{
		root:      b.root,
		clean:     filepath.Join(b.clean, name),
		resolved:  resolved,
		lstatPath: resolved,
		readPath:  resolved,
	}
	if b.root == nil {
		return child
	}
	if b.rel == "" || b.rel == "." {
		child.rel = name
		return child
	}
	child.rel = filepath.Join(b.rel, name)
	return child
}

func (b *boundPath) ioName() string {
	if b.root == nil {
		return b.readPath
	}
	return b.rel
}

func (b *boundPath) open() (*os.File, error) {
	return b.openFile(b.ioName(), os.O_RDONLY, 0)
}

func (b *boundPath) openFile(name string, flag int, perm os.FileMode) (*os.File, error) {
	var (
		f   *os.File
		err error
	)
	if b.root == nil {
		f, err = os.OpenFile(name, flag, perm)
	} else {
		f, err = b.root.OpenFile(name, flag, perm)
	}
	if err != nil {
		return nil, mapRootEscape(err)
	}
	return f, nil
}

func (b *boundPath) stat() (os.FileInfo, error) {
	var (
		info os.FileInfo
		err  error
	)
	if b.root == nil {
		info, err = os.Stat(b.readPath)
	} else {
		info, err = b.root.Stat(b.rel)
	}
	if err != nil {
		return nil, mapRootEscape(err)
	}
	return info, nil
}

func (b *boundPath) lstat() (os.FileInfo, error) {
	var (
		info os.FileInfo
		err  error
	)
	if b.root == nil {
		info, err = os.Lstat(b.lstatPath)
	} else {
		info, err = b.root.Lstat(b.rel)
	}
	if err != nil {
		return nil, mapRootEscape(err)
	}
	return info, nil
}

func (b *boundPath) readDir() ([]os.DirEntry, error) {
	f, err := b.open()
	if err != nil {
		return nil, err
	}
	entries, readErr := f.ReadDir(-1)
	closeErr := f.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, err
	}
	return entries, nil
}

func (b *boundPath) rename(oldName, newName string) error {
	var err error
	if b.root == nil {
		err = os.Rename(oldName, newName)
	} else {
		err = b.root.Rename(oldName, newName)
	}
	return mapRootEscape(err)
}

func (b *boundPath) remove(name string) error {
	var err error
	if b.root == nil {
		err = os.Remove(name)
	} else {
		err = b.root.Remove(name)
	}
	return mapRootEscape(err)
}

func (b *boundPath) tempIOName() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	name := ".aru-fs-push-" + hex.EncodeToString(buf[:])
	dir := filepath.Dir(b.ioName())
	if b.root != nil && dir == "." {
		return name, nil
	}
	return filepath.Join(dir, name), nil
}

func mapRootEscape(err error) error {
	if err == nil {
		return nil
	}
	sentinel, sentErr := rootEscapeSentinel()
	if sentErr != nil {
		return sentErr
	}
	if errors.Is(err, sentinel) {
		return proto.NewError(proto.FS_ROOT_ESCAPE, "fs path escapes allowed root")
	}
	return err
}

func isRootEscape(err error) bool {
	sentinel, sentErr := rootEscapeSentinel()
	if sentErr != nil {
		return false
	}
	return errors.Is(err, sentinel)
}

var (
	escapeOnce     sync.Once
	escapeSentinel error
	escapeSentErr  error
)

func rootEscapeSentinel() (error, error) {
	escapeOnce.Do(func() {
		root, err := os.OpenRoot(os.TempDir())
		if err != nil {
			escapeSentErr = err
			return
		}
		defer root.Close()
		_, err = root.Open("/")
		sentinel := leafError(err)
		if sentinel == nil || sentinel.Error() != "path escapes from parent" {
			escapeSentErr = errors.New("os.Root did not return the path-escape sentinel")
			return
		}
		escapeSentinel = sentinel
	})
	return escapeSentinel, escapeSentErr
}

func leafError(err error) error {
	for err != nil {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
	return nil
}

func dataDirError() error {
	return proto.NewError(proto.BAD_REQUEST, "push target is inside ARU DataDir")
}

func guardDataDir(target *boundPath, dataDir string) error {
	if dataDir == "" {
		return nil
	}
	_, canonicalData, err := canonicalPath(dataDir)
	if err != nil {
		return err
	}
	if within(canonicalData, target.resolved) {
		return dataDirError()
	}
	if target.root == nil {
		return nil
	}
	dataRel, ok := lexicalInside(canonicalData, target.root.Name())
	if !ok {
		return nil
	}
	parentRel := filepath.Dir(target.rel)
	if parentRel == "" {
		parentRel = "."
	}
	resolvedParent, err := resolveInRoot(target.root, parentRel)
	if err != nil {
		return err
	}
	if pathInside(dataRel, resolvedParent) {
		return dataDirError()
	}
	return nil
}

func pathInside(parent, path string) bool {
	if parent == "." {
		return true
	}
	return within(parent, path)
}

func resolveInRoot(root *os.Root, rel string) (string, error) {
	if rel == "" || rel == "." {
		return ".", nil
	}
	parts := splitRel(rel)
	var acc []string
	hops := 0
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(acc) == 0 {
				return "", proto.NewError(proto.FS_ROOT_ESCAPE, "fs path escapes allowed root")
			}
			acc = acc[:len(acc)-1]
			continue
		}
		cur := part
		if len(acc) > 0 {
			cur = filepath.Join(append(acc, part)...)
		}
		info, err := root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				acc = append(acc, part)
				acc = append(acc, parts...)
				return filepath.Join(acc...), nil
			}
			return "", mapRootEscape(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			acc = append(acc, part)
			continue
		}
		hops++
		if hops > 8 {
			return "", proto.NewError(proto.BAD_REQUEST, "fs path cannot be resolved: too many symlinks")
		}
		link, err := root.Readlink(cur)
		if err != nil {
			return "", mapRootEscape(err)
		}
		if filepath.IsAbs(link) {
			return "", proto.NewError(proto.FS_ROOT_ESCAPE, "fs path escapes allowed root")
		}
		parts = append(splitRel(link), parts...)
	}
	if len(acc) == 0 {
		return ".", nil
	}
	return filepath.Join(acc...), nil
}

func splitRel(path string) []string {
	if filepath.Separator != '/' {
		path = strings.ReplaceAll(path, "/", string(filepath.Separator))
	}
	return strings.Split(path, string(filepath.Separator))
}
