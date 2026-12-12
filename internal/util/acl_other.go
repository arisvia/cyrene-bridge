//go:build !windows

package util

import "os"

// RestrictToCurrentUser tightens path to owner-only access: 0o700 for a
// directory so it stays traversable, and 0o600 for a regular file so it is
// neither world-readable nor executable.
func RestrictToCurrentUser(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return os.Chmod(path, 0o700)
	}
	return os.Chmod(path, 0o600)
}
