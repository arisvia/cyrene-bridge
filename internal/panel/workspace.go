package panel

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// workspaceIDPattern keeps ids usable as a single path segment and as a tool
// argument: lowercase letters, digits, dash and underscore.
var workspaceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// normalizedWorkspace is a validated workspace registration.
type normalizedWorkspace struct {
	ID   string
	Path string
}

// normalizeWorkspace validates a registration request. It refuses system
// directories, the user's home root and the bridge's own state directory
// (docs/SECURITY.md §3).
func normalizeWorkspace(id, rawPath, dataDir string) (normalizedWorkspace, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !workspaceIDPattern.MatchString(id) {
		return normalizedWorkspace{}, errors.New("id must be 1-64 characters of a-z, 0-9, dash or underscore")
	}
	if strings.TrimSpace(rawPath) == "" {
		return normalizedWorkspace{}, errors.New("path is required")
	}
	if strings.ContainsRune(rawPath, 0) {
		return normalizedWorkspace{}, errors.New("path contains a NUL character")
	}
	abs, err := filepath.Abs(strings.TrimSpace(rawPath))
	if err != nil {
		return normalizedWorkspace{}, fmt.Errorf("path is not resolvable: %w", err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return normalizedWorkspace{}, fmt.Errorf("path does not exist: %w", err)
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return normalizedWorkspace{}, errors.New("path must be an existing directory")
	}
	lower := strings.ToLower(filepath.Clean(real))

	if lower == strings.ToLower(filepath.Clean(dataDir)) ||
		isWithin(strings.ToLower(filepath.Clean(dataDir)), lower) {
		return normalizedWorkspace{}, errors.New("the bridge state directory cannot be a workspace")
	}
	home, _ := os.UserHomeDir()
	for _, forbidden := range []string{
		`c:\windows`, `c:\program files`, `c:\program files (x86)`, `c:\programdata`,
		`c:\`, `c:\users`, `d:\`, `e:\`, `/`, `/etc`, `/usr`, `/bin`, `/sbin`, `/var`, `/boot`, `/proc`, `/sys`,
	} {
		if lower == forbidden {
			return normalizedWorkspace{}, fmt.Errorf("%s is a system directory and cannot be a workspace", real)
		}
	}
	if home != "" && lower == strings.ToLower(filepath.Clean(home)) {
		return normalizedWorkspace{}, errors.New("the home directory itself cannot be a workspace; pick a project folder")
	}
	return normalizedWorkspace{ID: id, Path: real}, nil
}

// isWithin reports whether path is inside root. Both must already be cleaned
// and lower-cased. Using filepath.Rel avoids the classic "C:\proj" vs
// "C:\project" prefix mistake on Windows.
func isWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// isHex reports whether s consists only of hex digits.
func isHex(s string) bool {
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return s != ""
}
