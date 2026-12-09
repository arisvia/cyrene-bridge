//go:build !windows

package store

import "os"

// restrictToCurrentUser tightens a path to owner-only access. On POSIX the
// mode passed to os.MkdirAll is honoured, so a chmod covers the case where a
// permissive umask widened it.
func restrictToCurrentUser(path string) error {
	return os.Chmod(path, 0o700)
}
