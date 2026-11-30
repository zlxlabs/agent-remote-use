package fs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// FSRootEscape 是 os.Root 拒绝越出已钉住允许根的路径时使用的错误码。
// 绝对符号链接即使目标仍在根内，也会被 os.Root 报成同一种逃逸。
const FSRootEscape = "FS_ROOT_ESCAPE"

// fsOpenGate 在路径已经映射到允许根之后、打开根句柄之前运行。
// 生产路径保持 nil。测试用它在打开前把父目录换成根外符号链接，不能并行。
var fsOpenGate func()

// boundPath 是一次路径映射的结果。
// 配置了 Roots 时，真正的打开、读目录、创建和 rename 只用 root+rel；
// clean/resolved/readPath/lstatPath 只服务结果字段，以及未配置 Roots 时的现行路径语义。
// 未配置 Roots 时 root 为 nil：不钉句柄，读写仍走进程能访问的绝对路径，
// 因为 os.Root 必须有一个根，改用 "/" 会把绝对符号链接改判为逃逸。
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
	fireOpenGate()
	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, pathError(err)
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
		// 解析结果在根内时，优先把用户路径的词法相对路径交给 os.Root，
		// 这样根内符号链接由句柄跟随，而不是先解析再按字符串打开。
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
	if isRootEscape(err) {
		return proto.NewError(FSRootEscape, "fs path escapes allowed root")
	}
	return err
}

func isRootEscape(err error) bool {
	for err != nil {
		if strings.Contains(err.Error(), "path escapes from parent") {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}
