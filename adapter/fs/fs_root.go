package fs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

var fsOpenGate func()

// fsPushGate 在第一次父目录判定通过之后、按路径再次打开之前运行。
var fsPushGate func()

// fsPushPinnedGate 在 retarget 把写入钉到已判定的父句柄之后、调用方创建文件之前运行。
var fsPushPinnedGate func()

// fsPushPublishedGate 在目标名发布（link/rename）成功之后、清理临时名之前运行。
var fsPushPublishedGate func()

// fsPushModeGate permits testing failures immediately before staging chmod.
var fsPushModeGate func(*os.File)

type boundPath struct {
	root      *os.Root
	rel       string
	clean     string
	resolved  string
	lstatPath string
	readPath  string
	owns      bool
	readInfo  os.FileInfo
	linkInfo  os.FileInfo
}

func bindReadPath(path string, in *fsdecl.Internal) (*boundPath, error) {
	b, err := bindPath(path, in.Roots)
	if err != nil || in.DataDir == "" {
		return b, err
	}
	if err := b.guardRead(in.DataDir, in.LeaseDir); err != nil {
		return nil, errors.Join(err, b.Close())
	}
	return b, nil
}

func bindPath(path string, roots []string) (*boundPath, error) {
	clean, resolved, err := canonicalPath(path)
	if err != nil {
		return nil, err
	}
	return bindCanonicalPath(clean, resolved, clean, roots)
}

func bindCanonicalPath(clean, resolved, lstatPath string, roots []string) (*boundPath, error) {
	b := &boundPath{clean: clean, resolved: resolved, lstatPath: lstatPath, readPath: resolved}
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

// bindPushPath resolves only the parent and preserves the final directory entry.
func bindPushPath(path string, in *fsdecl.Internal) (*boundPath, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, proto.NewError(proto.BAD_REQUEST, "fs path must be absolute")
	}
	clean := filepath.Clean(path)
	parentPath, name := filepath.Dir(clean), filepath.Base(clean)
	if parentPath == clean {
		name = "."
	}
	_, parentResolved, err := canonicalPath(parentPath)
	if err != nil {
		return nil, err
	}
	resolved := filepath.Join(parentResolved, name)
	target, err := bindCanonicalPath(clean, resolved, resolved, in.Roots)
	if err != nil {
		return nil, err
	}
	if err := guardDataDir(target, in.DataDir); err != nil {
		return nil, errors.Join(err, target.Close())
	}
	return target, nil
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
	f, err := b.openFile(b.ioName(), os.O_RDONLY, 0)
	if err != nil || b.readInfo == nil {
		return f, err
	}
	info, err := f.Stat()
	if err == nil {
		err = checkReadIdentity(b.readInfo, info)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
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
	return info, checkReadIdentity(b.readInfo, info)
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
	return info, checkReadIdentity(b.linkInfo, info)
}

func checkReadIdentity(expected, actual os.FileInfo) error {
	if expected != nil && !os.SameFile(expected, actual) {
		return proto.NewError(proto.FS_ROOT_ESCAPE, "fs path changed after DataDir check")
	}
	return nil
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
	visible := entries[:0]
	for _, entry := range entries {
		if !isPushTempName(entry.Name()) {
			visible = append(visible, entry)
		}
	}
	return visible, nil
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

func (b *boundPath) mkdir(name string, perm os.FileMode) error {
	if b.root == nil {
		return os.Mkdir(name, perm)
	}
	return mapRootEscape(b.root.Mkdir(name, perm))
}

func (b *boundPath) chmod(name string, perm os.FileMode) error {
	if b.root == nil {
		return os.Chmod(name, perm)
	}
	return mapRootEscape(b.root.Chmod(name, perm))
}

func (b *boundPath) tempIOName() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	name := pushTempPrefix + hex.EncodeToString(buf[:])
	dir := filepath.Dir(b.ioName())
	if b.root != nil && dir == "." {
		return name, nil
	}
	return filepath.Join(dir, name), nil
}

// pushTempPrefix 是 push 暂存名的固定前缀：遗留的暂存名不是用户产物。
const pushTempPrefix = ".aru-fs-push-"

// isPushTempName 判断名字是否为 push 生成的暂存名（前缀加 32 位小写十六进制）。
func isPushTempName(name string) bool {
	rest, ok := strings.CutPrefix(name, pushTempPrefix)
	if !ok || len(rest) != 32 {
		return false
	}
	for _, c := range rest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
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
	return proto.NewError(proto.BAD_REQUEST, "fs path is inside ARU DataDir")
}

// resolveDataDir shares the resolved-path check between reads and push.
// Push never passes a lease exemption.
func resolveDataDir(target, dataDir, leaseDir string) (string, error) {
	_, canonicalData, err := canonicalPath(dataDir)
	if err != nil || !within(canonicalData, target) {
		return canonicalData, err
	}
	if leaseDir != "" {
		_, canonicalLease, err := canonicalPath(leaseDir)
		if err != nil {
			return "", err
		}
		if within(canonicalLease, target) {
			return canonicalData, nil
		}
	}
	return "", dataDirError()
}

func (b *boundPath) guardRead(dataDir, leaseDir string) error {
	canonicalData, err := resolveDataDir(b.resolved, dataDir, leaseDir)
	if err != nil {
		return err
	}
	// Capture the target from a checked directory handle, then keep the
	// original os.Root lookup rules when opening it for the caller.
	parentPath := filepath.Dir(b.resolved)
	name := filepath.Base(b.resolved)
	if parentPath == b.resolved {
		name = "."
	}
	parent, err := os.OpenRoot(parentPath)
	if err != nil {
		return pathError(err)
	}
	defer parent.Close()
	info, err := parent.Lstat(name)
	if err != nil {
		return pathError(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return proto.NewError(proto.FS_ROOT_ESCAPE, "resolved fs path changed before DataDir check")
	}
	dir, err := parent.Open(".")
	if err != nil {
		return pathError(err)
	}
	defer dir.Close()
	if err := guardReadDir(dir, info, canonicalData, leaseDir); err != nil {
		return err
	}
	b.readInfo, b.linkInfo = info, info
	if b.clean != b.resolved {
		link, err := os.Lstat(b.clean)
		if err != nil {
			return pathError(err)
		}
		if link.Mode()&os.ModeSymlink != 0 {
			b.linkInfo = link
		}
	}
	return nil
}

func guardReadDir(dir *os.File, target os.FileInfo, dataDir, leaseDir string) error {
	data, err := os.Open(dataDir)
	if err != nil {
		return pathError(err)
	}
	defer data.Close()
	inside, err := containsReadTarget(dir, target, data, nil)
	if err != nil || !inside {
		return err
	}
	lease, err := os.Open(leaseDir)
	if err != nil {
		return dataDirError() // No usable lease directory means no exemption.
	}
	defer lease.Close()
	own, err := containsReadTarget(dir, target, lease, data)
	if err != nil {
		return err
	}
	if !own {
		return dataDirError()
	}
	return nil
}

func containsReadTarget(parent *os.File, target os.FileInfo, boundary, stop *os.File) (bool, error) {
	info, err := boundary.Stat()
	if err != nil || os.SameFile(target, info) {
		return err == nil, err
	}
	return dirInDataDir(parent, boundary, stop)
}

func guardDataDir(target *boundPath, dataDir string) error {
	if dataDir == "" {
		return nil
	}
	canonicalData, err := resolveDataDir(target.resolved, dataDir, "")
	if err != nil {
		return err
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

func firePushPublishedGate() {
	if fsPushPublishedGate != nil {
		fsPushPublishedGate()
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
