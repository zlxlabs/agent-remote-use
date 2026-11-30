//go:build windows

package fs

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openParentDir(dir *os.File) (*os.File, error) {
	name, err := windows.NewNTUnicodeString("..")
	if err != nil {
		return nil, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    name,
	}
	oa.Length = uint32(unsafe.Sizeof(*oa))
	var h windows.Handle
	err = windows.NtCreateFile(
		&h,
		windows.FILE_GENERIC_READ|windows.FILE_LIST_DIRECTORY,
		oa,
		&windows.IO_STATUS_BLOCK{},
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN,
		windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_DIRECTORY_FILE,
		0,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), dir.Name()+`\..`), nil
}
