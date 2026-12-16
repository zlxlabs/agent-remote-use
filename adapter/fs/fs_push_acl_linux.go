//go:build linux

package fs

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

const pushACL = "system.posix_acl_access"

func clearPushACL(f *os.File) error {
	err := unix.Fremovexattr(int(f.Fd()), pushACL)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil
	}
	return err
}
func readPushACL(f *os.File) ([]byte, error) {
	n, err := unix.Fgetxattr(int(f.Fd()), pushACL, nil)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b := make([]byte, n)
	n, err = unix.Fgetxattr(int(f.Fd()), pushACL, b)
	if err != nil {
		return nil, err
	}
	return b[:n], nil
}
func writePushACL(f *os.File, acl []byte) error {
	if acl == nil {
		return nil
	}
	return unix.Fsetxattr(int(f.Fd()), pushACL, acl, 0)
}
