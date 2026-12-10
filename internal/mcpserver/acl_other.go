//go:build !windows

package mcpserver

import "os"

// restrictToCurrentUser narrows a file's permissions to its owner.
//
// On POSIX the mode passed to OpenFile is enough, and a log file is created
// with 0o600, so nothing further is needed. The Windows build has to set the
// ACL explicitly because the mode is ignored there.
func restrictToCurrentUser(path string) error {
	return os.Chmod(path, 0o600)
}
