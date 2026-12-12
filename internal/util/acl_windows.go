//go:build windows

package util

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strings"
)

// RestrictToCurrentUser removes inherited permissions from path and grants
// only the current user and SYSTEM access.
//
// os.MkdirAll and os.WriteFile modes are ignored on Windows, so files and
// directories created with 0o600/0o700 still inherit the parent ACL, which on
// a default profile lets BUILTIN\Users read them. The bridge's database, panel
// secrets and command logs all carry sensitive state, so the ACL has to be set
// explicitly.
func RestrictToCurrentUser(path string) error {
	principal := ""
	if u := os.Getenv("USERNAME"); u != "" {
		if d := os.Getenv("USERDOMAIN"); d != "" {
			principal = d + `\` + u
		} else {
			principal = u
		}
	} else if cur, err := user.Current(); err == nil && cur.Username != "" {
		principal = cur.Username
	}
	if principal == "" {
		return fmt.Errorf("cannot determine the current user for %s", path)
	}
	args := []string{path, "/inheritance:r",
		"/grant:r", principal + ":(F)",
		"/grant:r", `NT AUTHORITY\SYSTEM:(F)`,
	}
	// On a directory, /inheritance:r leaves the inherited ACEs behind as
	// object-inheritable entries, so files created inside it would still grant
	// BUILTIN\Users read access. /remove:g drops those principals outright.
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		args = append(args,
			"/remove:g", `BUILTIN\Users`,
			"/remove:g", `NT AUTHORITY\Authenticated Users`,
			"/remove:g", "Everyone",
		)
	}
	out, err := exec.Command("icacls", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("icacls %s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}
