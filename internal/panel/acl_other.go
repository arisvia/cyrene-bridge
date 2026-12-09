//go:build !windows

package panel

import "os"

// restrictToCurrentUser tightens a file to owner-only access. On POSIX the
// mode passed to os.WriteFile is honoured, so a chmod is enough to cover the
// case where a permissive umask widened it.
func restrictToCurrentUser(path string) error {
	return os.Chmod(path, 0o600)
}
