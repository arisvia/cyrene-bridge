//go:build windows

package store

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// restrictToCurrentUser removes inherited permissions from path and grants
// only the current user and SYSTEM access.
//
// os.MkdirAll's mode is ignored on Windows, so a state directory created with
// 0o700 still inherits the parent ACL, which on a default profile lets
// BUILTIN\Users read it. The database holds token hashes, policies and
// workspace paths, so the ACL has to be set explicitly.
func restrictToCurrentUser(path string) error {
	user := os.Getenv("USERNAME")
	domain := os.Getenv("USERDOMAIN")
	if user == "" {
		return fmt.Errorf("cannot determine the current user for %s", path)
	}
	principal := user
	if domain != "" {
		principal = domain + `\` + user
	}
	args := []string{path, "/inheritance:r",
		"/grant:r", principal + ":(F)",
		"/grant:r", "NT AUTHORITY\\SYSTEM:(F)",
	}
	// On a directory, /inheritance:r leaves the inherited ACEs behind as
	// object-inheritable entries, so files created inside it would still grant
	// BUILTIN\Users read access. /remove:g drops those principals outright.
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		args = append(args,
			"/remove:g", "BUILTIN\\Users",
			"/remove:g", "NT AUTHORITY\\Authenticated Users",
			"/remove:g", "Everyone",
		)
	}
	out, err := exec.Command("icacls", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("icacls %s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}
