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

// fsPushGate 在第一次父目录判定通过之后、按路径再次打开之前运行。
var fsPushGate func()

// fsPushPinnedGate 在 retarget 把写入钉到已判定的父句柄之后、调用方创建文件之前运行。
var fsPushPinnedGate func()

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
		return guardUnrootedDataDir(target, canonicalData)
	}
	dataRel, ok := lexicalInside(canonicalData, target.root.Name())
	if !ok {
		return nil
	}
	parentRel := filepath.Dir(target.rel)
	if parentRel == "" || parentRel == "." {
		return nil
	}
	parent, err := judgeParent(target.root, parentRel, dataRel)
	if err != nil {
		return err
	}
	firePushGate()
	again, err := judgeParent(target.root, parentRel, dataRel)
	if err != nil {
		parent.Close()
		return err
	}
	if err := sameOpenParent(parent, again); err != nil {
		parent.Close()
		return err
	}
	return finishPinnedParent(target, parent, filepath.Base(target.rel))
}

func guardUnrootedDataDir(target *boundPath, canonicalData string) error {
	parentPath := filepath.Dir(target.resolved)
	data, err := os.Open(canonicalData)
	if err != nil {
		return pathError(err)
	}
	defer data.Close()
	parent, err := openJudgedParent(parentPath, data)
	if err != nil {
		return err
	}
	firePushGate()
	again, err := openJudgedParent(parentPath, data)
	if err != nil {
		parent.Close()
		return err
	}
	if err := sameOpenParent(parent, again); err != nil {
		parent.Close()
		return err
	}
	return finishPinnedParent(target, parent, filepath.Base(target.resolved))
}

func openJudgedParent(parentPath string, data *os.File) (*os.Root, error) {
	parent, err := os.OpenRoot(parentPath)
	if err != nil {
		return nil, pathError(err)
	}
	dir, err := parent.Open(".")
	if err != nil {
		parent.Close()
		return nil, pathError(err)
	}
	inside, err := dirInDataDir(dir, data, nil)
	closeErr := dir.Close()
	if err != nil || inside || closeErr != nil {
		parent.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		return nil, dataDirError()
	}
	return parent, nil
}

func sameOpenParent(parent, again *os.Root) error {
	same, err := sameRoot(parent, again)
	closeErr := again.Close()
	if err != nil {
		return err
	}
	if !same {
		return proto.NewError(proto.BAD_REQUEST, "fs path changed before push")
	}
	return closeErr
}

func finishPinnedParent(target *boundPath, parent *os.Root, rel string) error {
	if err := target.retarget(parent, rel); err != nil {
		return err
	}
	firePushPinnedGate()
	return nil
}

func firePushGate() {
	if fsPushGate != nil {
		fsPushGate()
	}
}

func firePushPinnedGate() {
	if fsPushPinnedGate != nil {
		fsPushPinnedGate()
	}
}

func (b *boundPath) retarget(parent *os.Root, rel string) error {
	var err error
	if b.owns && b.root != nil && b.root != parent {
		err = b.root.Close()
	}
	b.root = parent
	b.owns = true
	b.rel = rel
	return err
}

func judgeParent(root *os.Root, parentRel, dataRel string) (*os.Root, error) {
	parent, err := root.OpenRoot(parentRel)
	if err != nil {
		return nil, mapRootEscape(err)
	}
	inside, err := parentInDataDir(parent, root, dataRel)
	if err != nil || inside {
		parent.Close()
		if err != nil {
			return nil, err
		}
		return nil, dataDirError()
	}
	return parent, nil
}

func sameRoot(a, b *os.Root) (bool, error) {
	ai, err := a.Stat(".")
	if err != nil {
		return false, err
	}
	bi, err := b.Stat(".")
	if err != nil {
		return false, err
	}
	return os.SameFile(ai, bi), nil
}

func parentInDataDir(parent, root *os.Root, dataRel string) (bool, error) {
	dir, err := parent.Open(".")
	if err != nil {
		return false, mapRootEscape(err)
	}
	defer dir.Close()
	data, err := root.Open(dataRel)
	if err != nil {
		return false, mapRootEscape(err)
	}
	defer data.Close()
	stop, err := root.Open(".")
	if err != nil {
		return false, mapRootEscape(err)
	}
	defer stop.Close()
	return dirInDataDir(dir, data, stop)
}

func dirInDataDir(dir, data, stop *os.File) (bool, error) {
	dataInfo, err := data.Stat()
	if err != nil {
		return false, err
	}
	var stopInfo os.FileInfo
	if stop != nil {
		stopInfo, err = stop.Stat()
		if err != nil {
			return false, err
		}
	}
	cur := dir
	var extra *os.File
	defer func() {
		if extra != nil {
			extra.Close()
		}
	}()
	var seen []os.FileInfo
	for {
		info, err := cur.Stat()
		if err != nil {
			return false, err
		}
		if os.SameFile(info, dataInfo) {
			return true, nil
		}
		if stop != nil && os.SameFile(info, stopInfo) {
			return false, nil
		}
		for _, prev := range seen {
			if os.SameFile(prev, info) {
				return false, proto.NewError(proto.BAD_REQUEST, "fs parent walk cycled")
			}
		}
		seen = append(seen, info)
		next, err := openParentDir(cur)
		if err != nil {
			return false, err
		}
		nextInfo, err := next.Stat()
		if err != nil {
			next.Close()
			return false, err
		}
		if os.SameFile(nextInfo, info) {
			next.Close()
			if stop == nil {
				return false, nil
			}
			return false, proto.NewError(proto.FS_ROOT_ESCAPE, "fs path escapes allowed root")
		}
		if extra != nil {
			extra.Close()
		}
		extra = next
		cur = next
	}
}
