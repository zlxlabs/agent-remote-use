//go:build !windows

package ego

import "errors"

func readFileVersion(string) (string, error) {
	return "", errors.New("file version information is available only on windows")
}
