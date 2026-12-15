//go:build windows

package util

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strings"
)

const (
	sidSystem         = "S-1-5-18"     // NT AUTHORITY\SYSTEM
	sidAdministrators = "S-1-5-32-544" // BUILTIN\Administrators
	sidUsers          = "S-1-5-32-545" // BUILTIN\Users
	sidAuthUsers      = "S-1-5-11"     // NT AUTHORITY\Authenticated Users
	sidEveryone       = "S-1-1-0"      // Everyone
)

// RestrictToCurrentUser removes inherited permissions from path and grants
// only the current user and SYSTEM access (plus Administrators when running as
// SYSTEM, such as under Windows Task Scheduler).
//
// os.MkdirAll and os.WriteFile modes are ignored on Windows, so files and
// directories created with 0o600/0o700 still inherit the parent ACL, which on
// a default profile lets BUILTIN\Users read them. The bridge's database, panel
// secrets and command logs all carry sensitive state, so the ACL has to be set
// explicitly.
func RestrictToCurrentUser(path string) error {
	principal := currentPrincipal()
	if principal == "" {
		return fmt.Errorf("cannot determine the current user for %s", path)
	}
	info, err := os.Stat(path)
	isDir := err == nil && info.IsDir()
	args := buildIcaclsArgs(path, principal, isDir)
	out, err := exec.Command("icacls", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("icacls %s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// currentPrincipal resolves the running account for icacls. Preferring the
// token SID from user.Current() avoids two Windows pitfalls: under SYSTEM
// (Task Scheduler), USERNAME is "<COMPUTERNAME>$" which icacls cannot map,
// and localized Windows builds translate built-in account names.
func currentPrincipal() string {
	if cur, err := user.Current(); err == nil {
		if strings.HasPrefix(cur.Uid, "S-1-") {
			return "*" + cur.Uid
		}
		if cur.Username != "" {
			return cur.Username
		}
	}
	if u := os.Getenv("USERNAME"); u != "" {
		if d := os.Getenv("USERDOMAIN"); d != "" {
			return d + `\` + u
		}
		return u
	}
	return ""
}

func buildIcaclsArgs(path, principal string, isDir bool) []string {
	args := []string{path, "/inheritance:r", "/grant:r", principal + ":(F)"}
	if strings.EqualFold(principal, "*"+sidSystem) || strings.EqualFold(principal, `NT AUTHORITY\SYSTEM`) {
		args = append(args, "/grant:r", "*"+sidAdministrators+":(F)")
	} else {
		args = append(args, "/grant:r", "*"+sidSystem+":(F)")
	}
	// On a directory, /inheritance:r leaves the inherited ACEs behind as
	// object-inheritable entries, so files created inside it would still grant
	// BUILTIN\Users read access. /remove:g drops those principals outright.
	if isDir {
		args = append(args,
			"/remove:g", "*"+sidUsers,
			"/remove:g", "*"+sidAuthUsers,
			"/remove:g", "*"+sidEveryone,
		)
	}
	return args
}
