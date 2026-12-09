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
// directories and everything under them, the user's home root, UNC and device
// paths, and the bridge's own state directory (docs/SECURITY.md §3).
func normalizeWorkspace(id, rawPath, dataDir string) (normalizedWorkspace, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !workspaceIDPattern.MatchString(id) {
		return normalizedWorkspace{}, errors.New("id must be 1-64 characters of a-z, 0-9, dash or underscore")
	}
	raw := strings.TrimSpace(rawPath)
	if raw == "" {
		return normalizedWorkspace{}, errors.New("path is required")
	}
	if strings.ContainsRune(raw, 0) {
		return normalizedWorkspace{}, errors.New("path contains a NUL character")
	}
	// Reject UNC (\\server\share) and device (\\.\PhysicalDrive0) paths, and
	// the \\?\ extended-length prefix that would otherwise disguise a system
	// directory as a different string.
	if strings.HasPrefix(raw, `\\`) || strings.HasPrefix(raw, `//`) {
		return normalizedWorkspace{}, errors.New("UNC and device paths cannot be workspaces")
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return normalizedWorkspace{}, fmt.Errorf("path is not resolvable: %w", err)
	}
	if strings.HasPrefix(abs, `\\`) {
		return normalizedWorkspace{}, errors.New("UNC and device paths cannot be workspaces")
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return normalizedWorkspace{}, fmt.Errorf("path does not exist: %w", err)
	}
	if strings.HasPrefix(real, `\\`) {
		return normalizedWorkspace{}, errors.New("UNC and device paths cannot be workspaces")
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return normalizedWorkspace{}, errors.New("path must be an existing directory")
	}
	lower := strings.ToLower(filepath.Clean(real))

	if isWithin(strings.ToLower(filepath.Clean(dataDir)), lower) {
		return normalizedWorkspace{}, errors.New("the bridge state directory cannot be a workspace")
	}
	// Containment, not equality: C:\Windows\System32 is just as off-limits as
	// C:\Windows. C:\Users is deliberately not in the list: real projects live
	// under the home directory, and only the home directory itself is refused
	// below. Volume roots are compared for equality instead, because every
	// path is inside some volume.
	for _, forbidden := range forbiddenRoots(lower) {
		clean := strings.ToLower(filepath.Clean(forbidden))
		if clean == lower || (clean != volumeRootOf(clean) && isWithin(clean, lower)) {
			return normalizedWorkspace{}, fmt.Errorf("%s is inside a system directory and cannot be a workspace", real)
		}
	}
	if home, _ := os.UserHomeDir(); home != "" && lower == strings.ToLower(filepath.Clean(home)) {
		return normalizedWorkspace{}, errors.New("the home directory itself cannot be a workspace; pick a project folder")
	}
	return normalizedWorkspace{ID: id, Path: real}, nil
}

// forbiddenRoots returns the system locations a workspace may not live in or
// under, for the platform the path belongs to.
func forbiddenRoots(lowerPath string) []string {
	if strings.HasPrefix(lowerPath, "/") {
		// "/" itself is equality-only (see normalizeWorkspace); the rest are
		// containment roots.
		return []string{"/", "/etc", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/var", "/boot", "/proc", "/sys", "/dev", "/root"}
	}
	roots := []string{
		`c:\windows`, `c:\program files`, `c:\program files (x86)`, `c:\programdata`,
		`c:\users\all users`, `c:\users\default`, `c:\users\default user`, `c:\users\public`,
	}
	// Any drive root: a workspace must be a project folder, never a volume.
	if vol := filepath.VolumeName(lowerPath); vol != "" {
		roots = append(roots, strings.ToLower(vol)+`\`)
	}
	return roots
}

// volumeRootOf reports the volume root of a path ("c:\" for "c:\windows"), or
// the path itself when it has no volume.
func volumeRootOf(lowerPath string) string {
	if vol := filepath.VolumeName(lowerPath); vol != "" {
		return strings.ToLower(vol) + `\`
	}
	return lowerPath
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
