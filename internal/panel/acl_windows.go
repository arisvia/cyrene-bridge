//go:build windows

package panel

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// restrictToCurrentUser removes inherited permissions from path and grants
// only the current user (and SYSTEM, which owns the scheduled-task service
// account) access.
//
// os.WriteFile's mode is ignored on Windows: a file created with 0o600 still
// inherits the parent directory's ACL, which on a default profile grants
// BUILTIN\Users read access. That would expose the panel password and the
// HMAC session key to every local account, so the ACL has to be set
// explicitly.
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

	// /inheritance:r drops inherited ACEs; /grant:r replaces any existing
	// grant for the principal. SYSTEM keeps access so the service account
	// can still read the state.
	args := []string{path, "/inheritance:r",
		"/grant:r", principal + ":(F)",
		"/grant:r", "NT AUTHORITY\\SYSTEM:(F)",
	}
	out, err := exec.Command("icacls", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("icacls %s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}
