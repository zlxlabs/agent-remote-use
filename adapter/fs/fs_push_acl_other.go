//go:build !linux

package fs

import "os"

func clearPushACL(*os.File) error          { return nil }
func readPushACL(*os.File) ([]byte, error) { return nil, nil }
func writePushACL(*os.File, []byte) error  { return nil }
