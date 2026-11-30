package ego

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

func processArgs(pid int) ([]string, error) {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(b) < 4 {
		return nil, errors.New("missing process argument count")
	}
	argc := int(binary.NativeEndian.Uint32(b[:4]))
	// The executable path and alignment padding precede argv; the argument
	// count keeps any following environment strings out of the match.
	_, rest, ok := strings.Cut(string(b[4:]), "\x00")
	args := strings.Split(strings.TrimLeft(rest, "\x00"), "\x00")
	if !ok || argc < 1 || argc >= len(args) {
		return nil, errors.New("invalid process argument data")
	}
	return args[1:argc], nil
}

func processStartTime(pid int) (string, error) {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	t := p.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", t.Sec, t.Usec), nil
}
