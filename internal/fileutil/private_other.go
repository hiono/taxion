//go:build !windows

package fileutil

import "os"

func RestrictDirectory(path string) error {
	return os.Chmod(path, 0700)
}
