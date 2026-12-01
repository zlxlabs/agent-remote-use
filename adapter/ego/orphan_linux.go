package ego

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var readProcFile = os.ReadFile

func processArgs(pid int) ([]string, error) {
	b, err := readProcFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")[1:], nil
}

func processStartTime(pid int) (string, error) {
	b, err := readProcFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", err
	}
	// comm can contain spaces and parentheses; starttime is field 22.
	i := strings.LastIndexByte(string(b), ')')
	fields := strings.Fields(string(b[i+1:]))
	if i < 0 || len(fields) <= 19 {
		return "", errors.New("invalid process stat")
	}
	return fields[19], nil
}
