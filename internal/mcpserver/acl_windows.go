//go:build windows

package mcpserver

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// restrictToCurrentUser removes inherited permissions from path and grants
// only the current user and SYSTEM access.
//
// os.MkdirAll's mode is ignored on Windows, so a log file created with 0o600
// still inherits the parent ACL, which on a default profile lets
// BUILTIN\Users read it. A command's output can carry anything the command
// printed, so the ACL has to be set explicitly rather than inherited.
//
// This mirrors the store's own helper for the database and the panel secrets;
// the two cannot share one function because that one is unexported, and the
// log directory is the mcpserver layer's to protect.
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
