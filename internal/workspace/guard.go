// Package workspace resolves tool-supplied paths against a registered
// workspace root.
//
// It is the single place that decides whether a path the model asked for is
// inside a workspace. The panel and the MCP tools both go through it, so the
// answer cannot drift between them (docs/SECURITY.md §3).
package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Sentinel errors. Handlers turn these into actionable messages for the model,
// so each one names a distinct thing the caller can fix.
var (
	// ErrInvalidPath means the string cannot be a path at all: empty, NUL
	// bearing, a URL, or a UNC/device path.
	ErrInvalidPath = errors.New("path is not a usable file path")
	// ErrNotFound means the path does not exist. It is deliberately distinct
	// from ErrOutsideWorkspace so a model is not told "does not exist" for a
	// file it must never learn about.
	ErrNotFound = errors.New("path does not exist")
	// ErrOutsideWorkspace means the path resolves outside the workspace root,
	// including through a symbolic link.
	ErrOutsideWorkspace = errors.New("path is outside the workspace")
	// ErrProtectedPath means the path is inside the workspace but must not be
	// read: the bridge's own state directory, or a Git directory.
	ErrProtectedPath = errors.New("path is protected")
)

// Guard resolves paths for one workspace.
type Guard struct {
	// root is the symlink-resolved workspace directory.
	root string
	// rootLower is root cleaned and lower-cased, for the containment test.
	rootLower string
	// dataDir is the bridge state directory, which is never readable through a
	// tool even when it happens to sit inside a workspace.
	dataDir string
}

// New returns a Guard for root. The root is re-resolved on every call rather
// than trusted from registration time: a directory can be replaced by a
// symbolic link after it was registered.
func New(root, dataDir string) (*Guard, error) {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("workspace root is not resolvable: %w", err)
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return nil, errors.New("workspace root is not a directory")
	}
	g := &Guard{
		root:      real,
		rootLower: lower(real),
		dataDir:   dataDir,
	}
	if dataDir != "" {
		if d, err := filepath.EvalSymlinks(dataDir); err == nil {
			g.dataDir = d
		}
	}
	return g, nil
}

// Root returns the resolved workspace root.
func (g *Guard) Root() string { return g.root }

// Resolve turns a tool-supplied path into an absolute path that is proven to
// be inside the workspace.
//
// The returned path is the link-resolved one, and callers must operate on it
// rather than on the original string: that way the read goes to the file the
// check approved, not to whatever the caller's spelling of the path happens to
// resolve to.
//
// It does not close the window entirely. The check and the read are two
// separate opens of a path, so a writer who replaces a directory component with
// a junction between them can still redirect the read. Closing that would mean
// opening the file once and reading through the same handle, which the read
// layer does not do; a caller that needs that guarantee has to re-check
// containment after opening. The window needs a concurrent local writer who
// already has write access to the workspace, which is a much narrower threat
// than a model asking for a path outside it.
func (g *Guard) Resolve(rel string) (string, error) {
	if err := validateSyntax(rel); err != nil {
		return "", err
	}

	// Join first, then resolve: a relative path is always interpreted against
	// the workspace root, never against the bridge's working directory.
	abs := rel
	if !filepath.IsAbs(rel) {
		abs = filepath.Join(g.root, rel)
	}
	abs = filepath.Clean(abs)

	// Lexical containment is checked before anything touches the filesystem,
	// and again after symlinks are resolved. The first check is what makes a
	// path outside the workspace report ErrOutsideWorkspace whether or not it
	// exists: reporting ErrNotFound for the missing ones would let a caller
	// probe for the existence of arbitrary paths on this machine.
	if !isWithin(g.rootLower, lower(abs)) {
		return "", ErrOutsideWorkspace
	}

	real, err := resolveLinks(abs)
	if err != nil {
		// A path whose parent is a file, or a broken link, is also "not there".
		return "", ErrNotFound
	}

	if !isWithin(g.rootLower, lower(real)) {
		return "", ErrOutsideWorkspace
	}
	if err := g.checkProtected(real); err != nil {
		return "", err
	}
	return real, nil
}

// maxLinkHops bounds link resolution, so a cycle of links fails instead of
// spinning.
const maxLinkHops = 16

// resolveLinks follows every link in the path, including Windows junctions.
//
// filepath.EvalSymlinks alone is not enough: on Windows a junction (mount
// point) is reported as ModeIrregular rather than ModeSymlink, so EvalSymlinks
// treats it as an ordinary directory and hands it back unresolved. A junction
// inside the workspace pointing at C:\Users\me\.ssh would then pass the
// containment test and be listed or read as if it were workspace content.
//
// Each component is walked in turn, because a link in the middle of a path is
// invisible to a single Lstat on the full path: Lstat("out/id_rsa") stats the
// file, not the junction named "out". Walking component by component also
// means a link that points back up the tree cannot be used to re-enter the
// workspace under a name the protected-path test would not recognise.
func resolveLinks(abs string) (string, error) {
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs, vol)
	parts := strings.Split(rest, string(filepath.Separator))

	current := vol + string(filepath.Separator)
	for _, part := range parts {
		if part == "" {
			continue
		}
		next := filepath.Join(current, part)
		// Resolve this component, following links until a real entry is
		// reached. A cycle is bounded by maxLinkHops.
		resolved, err := followOne(next)
		if err != nil {
			return "", err
		}
		current = resolved
	}
	return normaliseComponents(current), nil
}

// followOne resolves a single path component, following links until it names
// a real entry.
func followOne(path string) (string, error) {
	current := path
	for hop := 0; hop < maxLinkHops; hop++ {
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 && info.Mode()&os.ModeIrregular == 0 {
			return current, nil
		}
		dest, err := os.Readlink(current)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(dest) {
			dest = filepath.Join(filepath.Dir(current), dest)
		}
		current = filepath.Clean(dest)
	}
	return "", errors.New("too many levels of symbolic links")
}

// normaliseComponents strips the trailing dots and spaces Win32 ignores when
// it opens a name, so ".git." and ".git " are recognised as ".git". A
// component that would normalise away entirely is left alone, so the open
// fails rather than silently reaching a different name.
func normaliseComponents(p string) string {
	vol := filepath.VolumeName(p)
	rest := strings.TrimPrefix(p, vol)
	parts := strings.Split(rest, string(filepath.Separator))
	for i, part := range parts {
		if trimmed := strings.TrimRight(part, ". "); trimmed != "" {
			parts[i] = trimmed
		}
	}
	return vol + strings.Join(parts, string(filepath.Separator))
}

// validateSyntax rejects strings that cannot be a path inside a workspace,
// before any filesystem call touches them.
func validateSyntax(rel string) error {
	if rel == "" {
		return fmt.Errorf("%w: path is empty", ErrInvalidPath)
	}
	if strings.ContainsRune(rel, 0) {
		return fmt.Errorf("%w: path contains a NUL character", ErrInvalidPath)
	}
	// UNC (\\server\share) and device (\\.\PhysicalDrive0) paths, plus the
	// \\?\ extended-length prefix that would disguise a system directory as a
	// different string.
	if strings.HasPrefix(rel, `\\`) || strings.HasPrefix(rel, `//`) {
		return fmt.Errorf("%w: UNC and device paths are not allowed", ErrInvalidPath)
	}
	// A URL such as file:///etc/passwd or https://example.com/x. A single
	// letter scheme is left alone because that is a Windows drive letter
	// ("C:\..."), which is a legitimate absolute path.
	if i := strings.IndexByte(rel, ':'); i > 1 {
		scheme := strings.ToLower(rel[:i])
		if isScheme(scheme) && strings.HasPrefix(rel[i+1:], "//") {
			return fmt.Errorf("%w: %s URLs are not file paths", ErrInvalidPath, scheme)
		}
	}
	return nil
}

func isScheme(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case (r >= '0' && r <= '9') || r == '+' || r == '-' || r == '.':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// checkProtected refuses paths that are inside the workspace but must never be
// read through a tool.
func (g *Guard) checkProtected(real string) error {
	// Win32 ignores trailing dots and spaces in a path component, so ".git."
	// and ".git " open ".git". The name is normalised here rather than at each
	// call site, because a caller that builds a path itself (a file that does
	// not exist yet) never goes through resolveLinks.
	normalised := normaliseComponents(real)
	if g.dataDir != "" && isWithin(lower(g.dataDir), lower(normalised)) {
		return fmt.Errorf("%w: the bridge state directory is not readable", ErrProtectedPath)
	}
	// A Git directory holds configuration that may embed credentials in remote
	// URLs, and object files that are not source. The git tools read the
	// repository through git itself, so nothing needs raw access here.
	//
	// The test is against the path relative to the workspace root: splitting
	// the absolute path would also refuse a workspace that merely lives under a
	// directory named .git, which is legal.
	rel, err := filepath.Rel(g.root, normalised)
	if err != nil {
		return fmt.Errorf("%w: path is not relative to the workspace", ErrProtectedPath)
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.EqualFold(part, ".git") {
			return fmt.Errorf("%w: the .git directory is not readable; use the git tools", ErrProtectedPath)
		}
	}
	return nil
}

// IsProtected reports whether a path inside this workspace must not be read
// through a tool, and why.
//
// The walkers use it to make the same decision Resolve makes: a directory walk
// that opened files on its own would otherwise hand back the panel password and
// the .git credentials that read_file refuses. One function decides, so the
// two cannot drift.
func (g *Guard) IsProtected(path string) error { return g.checkProtected(path) }

// lower cleans and lower-cases a path for comparison. Windows paths are
// case-insensitive, so both sides must be folded before the containment test.
func lower(p string) string {
	return strings.ToLower(filepath.Clean(p))
}

// isWithin reports whether path is inside root. Both must already be cleaned
// and lower-cased. filepath.Rel avoids the classic "C:\proj" vs "C:\project"
// prefix mistake on Windows.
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

// IsWithin is the exported form used by the panel's registration checks, so
// both sides share one containment test.
func IsWithin(root, path string) bool { return isWithin(lower(root), lower(path)) }
