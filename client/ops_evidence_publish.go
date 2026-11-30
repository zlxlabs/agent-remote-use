package client

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func publishEvidence(root *os.Root, stage string, link func(string, string) error) error {
	// WalkDir 按字典序先访问父目录，预检完整通过前不发布任何成员。
	type member struct {
		path string
		dir  bool
	}
	var pending []member
	if err := fs.WalkDir(root.FS(), stage, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == stage {
			return err
		}
		rel := strings.TrimPrefix(path, stage+"/")
		info, err := root.Lstat(rel)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			pending = append(pending, member{path: rel, dir: entry.IsDir()})
		case err != nil:
			return err
		case !entry.IsDir() || !info.IsDir():
			return proto.NewError(proto.BAD_REQUEST, "evidence output member already exists: "+rel)
		}
		return nil
	}); err != nil {
		return err
	}

	for i, member := range pending {
		var err error
		if member.dir {
			err = root.Mkdir(member.path, 0o700)
		} else {
			// 硬链接原子拒绝同名路径，包括预检之后才出现的文件。
			// 源文件仍在暂存区，由 unpackEvidence 的清理一并摘除。
			err = link(stage+"/"+member.path, member.path)
		}
		if err != nil {
			// 只撤回本次成功新建的对象；逆序确保先删文件和子目录。
			for j := i - 1; j >= 0; j-- {
				if removeErr := root.Remove(pending[j].path); removeErr != nil {
					err = errors.Join(err, removeErr)
				}
			}
			return err
		}
	}
	return nil
}
