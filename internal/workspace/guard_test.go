package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// newFixture builds a workspace with a few files and returns its root.
func newFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, "src", "nested"))
	mustWrite(t, filepath.Join(root, "src", "main.go"), "package main\n\nfunc main() {}\n")
	mustWrite(t, filepath.Join(root, "README.md"), "# hello\n")
	mustWrite(t, filepath.Join(root, "src", "nested", "deep.txt"), "deep\n")
	mustMkdir(t, filepath.Join(root, ".git"))
	mustWrite(t, filepath.Join(root, ".git", "config"), "[core]\n")
	return root
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, body string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newGuard(t *testing.T, root, dataDir string) *Guard {
	t.Helper()
	g, err := New(root, dataDir)
	if err != nil {
		t.Fatalf("New(%q): %v", root, err)
	}
	return g
}

func TestResolveAcceptsPathsInsideTheWorkspace(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	for _, rel := range []string{
		"README.md",
		"./README.md",
		"src/main.go",
		"src/nested/deep.txt",
		filepath.Join(root, "src", "main.go"), // absolute is fine too
	} {
		got, err := g.Resolve(rel)
		if err != nil {
			t.Errorf("Resolve(%q): %v", rel, err)
			continue
		}
		if !IsWithin(g.Root(), got) {
			t.Errorf("Resolve(%q) = %q, outside the root %q", rel, got, g.Root())
		}
	}
}

func TestResolveRejectsTraversal(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	// A file that exists outside the workspace, so a passing case would mean a
	// real escape rather than a missing-file error.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	mustWrite(t, outside, "secret\n")

	for _, rel := range []string{
		"../secret.txt",
		"..",
		"src/../../secret.txt",
		"src/../../../../../../etc/passwd",
		outside, // an absolute path that is simply elsewhere
	} {
		_, err := g.Resolve(rel)
		if err == nil {
			t.Errorf("Resolve(%q) succeeded; it must not", rel)
			continue
		}
		if !errors.Is(err, ErrOutsideWorkspace) {
			t.Errorf("Resolve(%q) = %v, want ErrOutsideWorkspace", rel, err)
		}
	}
}

// The traversal cases above must be refused as "outside", not as "not found":
// a model that can distinguish the two learns whether a path exists on disk.
func TestResolveDoesNotRevealExistenceOutsideTheWorkspace(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	outsideDir := t.TempDir()
	existing := filepath.Join(outsideDir, "there.txt")
	mustWrite(t, existing, "x\n")
	missing := filepath.Join(outsideDir, "not-there.txt")

	_, errExisting := g.Resolve(existing)
	_, errMissing := g.Resolve(missing)
	if errors.Is(errExisting, ErrNotFound) {
		t.Error("an existing file outside the workspace was reported as not found")
	}
	if !errors.Is(errExisting, ErrOutsideWorkspace) || !errors.Is(errMissing, ErrOutsideWorkspace) {
		t.Errorf("got %v and %v, want both ErrOutsideWorkspace", errExisting, errMissing)
	}
}

func TestResolveRejectsInvalidSyntax(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	for _, rel := range []string{
		"",
		"nul\x00byte",
		`\\server\share\file`,
		`\\?\C:\Windows\System32`,
		"//server/share/file",
		"file:///etc/passwd",
		"https://example.com/x",
	} {
		if _, err := g.Resolve(rel); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Resolve(%q) = %v, want ErrInvalidPath", rel, err)
		}
	}
}

// A Windows drive letter is an absolute path, not a URL scheme.
func TestResolveAcceptsWindowsDriveLetters(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive letters only exist on Windows")
	}
	root := newFixture(t)
	g := newGuard(t, root, "")
	abs := filepath.Join(root, "README.md")
	if !strings.Contains(abs, ":") {
		t.Fatalf("fixture path %q has no drive letter", abs)
	}
	if _, err := g.Resolve(abs); err != nil {
		t.Errorf("Resolve(%q): %v", abs, err)
	}
}

func TestResolveRefusesProtectedPaths(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	for _, rel := range []string{".git", ".git/config", filepath.Join(root, ".git", "config")} {
		if _, err := g.Resolve(rel); !errors.Is(err, ErrProtectedPath) {
			t.Errorf("Resolve(%q) = %v, want ErrProtectedPath", rel, err)
		}
	}
}

// A workspace that merely lives under a directory called .git is legal; only
// the workspace's own .git is protected.
func TestResolveAllowsWorkspaceUnderADotGitParent(t *testing.T) {
	parent := t.TempDir()
	gitish := filepath.Join(parent, ".git", "worktrees", "feature")
	mustMkdir(t, gitish)
	mustWrite(t, filepath.Join(gitish, "file.txt"), "x\n")

	g := newGuard(t, gitish, "")
	if _, err := g.Resolve("file.txt"); err != nil {
		t.Errorf("Resolve(\"file.txt\") under a .git parent: %v", err)
	}
}

func TestResolveRefusesTheStateDirectory(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, ".state")
	mustMkdir(t, state)
	mustWrite(t, filepath.Join(state, "data.sqlite"), "x")
	mustWrite(t, filepath.Join(root, "ok.txt"), "x")

	g := newGuard(t, root, state)
	if _, err := g.Resolve(".state/data.sqlite"); !errors.Is(err, ErrProtectedPath) {
		t.Errorf("state directory = %v, want ErrProtectedPath", err)
	}
	if _, err := g.Resolve("ok.txt"); err != nil {
		t.Errorf("a normal file next to the state directory was refused: %v", err)
	}
}

func TestResolveReportsMissingFiles(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	_, err := g.Resolve("src/nope.go")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("Resolve(missing) = %v, want ErrNotFound", err)
	}
}

// A symbolic link that points outside the workspace is the case EvalSymlinks
// exists for: the link itself is inside, its target is not.
func TestResolveFollowsSymlinksOutOfTheWorkspace(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	mustWrite(t, target, "secret\n")

	link := filepath.Join(root, "escape.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("this platform cannot create symlinks: %v", err)
	}
	if _, err := g.Resolve("escape.txt"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Errorf("Resolve through a symlink = %v, want ErrOutsideWorkspace", err)
	}

	// A link that points at a directory inside the workspace is fine.
	inner := filepath.Join(root, "src")
	inside := filepath.Join(root, "inside-link")
	if err := os.Symlink(inner, inside); err != nil {
		t.Skipf("this platform cannot create symlinks: %v", err)
	}
	if _, err := g.Resolve(filepath.Join("inside-link", "main.go")); err != nil {
		t.Errorf("Resolve through an internal symlink: %v", err)
	}
}

// The returned path must be the resolved one, so a read goes to the file the
// check approved rather than to whatever the caller's spelling resolves to.
// (It does not make the two operations atomic — see the note on Resolve.)
func TestResolveReturnsTheResolvedPath(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	link := filepath.Join(root, "alias.go")
	if err := os.Symlink(filepath.Join(root, "src", "main.go"), link); err != nil {
		t.Skipf("this platform cannot create symlinks: %v", err)
	}
	got, err := g.Resolve("alias.go")
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(root, "src", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(got, want) {
		t.Errorf("Resolve = %q, want the resolved target %q", got, want)
	}
}

// A prefix that merely starts with the root's name is not inside the root:
// C:\proj versus C:\project.
func TestIsWithinRejectsSiblingPrefixes(t *testing.T) {
	root := filepath.Join(t.TempDir(), "proj")
	mustMkdir(t, root)
	sibling := filepath.Join(filepath.Dir(root), "project")
	mustMkdir(t, sibling)

	if IsWithin(root, sibling) {
		t.Errorf("IsWithin(%q, %q) = true; a sibling prefix is not inside", root, sibling)
	}
	if !IsWithin(root, filepath.Join(root, "a", "b")) {
		t.Error("a nested path should be inside")
	}
	if !IsWithin(root, root) {
		t.Error("the root itself should be inside")
	}
}

// Windows compares case-insensitively; a path that differs only in case is the
// same file.
func TestIsWithinIsCaseInsensitiveOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("case folding only matters on Windows")
	}
	root := filepath.Join(t.TempDir(), "Proj")
	mustMkdir(t, root)
	if !IsWithin(root, filepath.Join(root, "Sub")) {
		t.Error("IsWithin should fold case on Windows")
	}
	if !IsWithin(strings.ToUpper(root), filepath.Join(root, "x")) {
		t.Error("IsWithin should fold case on both sides")
	}
}

func TestNewRejectsAMissingRoot(t *testing.T) {
	if _, err := New(filepath.Join(t.TempDir(), "nope"), ""); err == nil {
		t.Error("New accepted a root that does not exist")
	}
}

func TestNewRejectsAFileRoot(t *testing.T) {
	f := filepath.Join(t.TempDir(), "file.txt")
	mustWrite(t, f, "x")
	if _, err := New(f, ""); err == nil {
		t.Error("New accepted a file as a workspace root")
	}
}

// A Windows junction is reported as ModeIrregular, not ModeSymlink, so
// filepath.EvalSymlinks hands it back unresolved and a containment test on that
// string passes. The guard has to follow it by hand.
func TestResolveRefusesAJunctionToOutside(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions only exist on Windows")
	}
	root := newFixture(t)
	g := newGuard(t, root, "")

	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "id_rsa"), "PRIVATE KEY\n")
	link := filepath.Join(root, "out")
	if err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).Run(); err != nil {
		t.Skipf("this machine cannot create a junction: %v", err)
	}

	if _, err := g.Resolve("out"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Errorf("Resolve through a junction = %v, want ErrOutsideWorkspace", err)
	}
	if _, err := g.Resolve("out/id_rsa"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Errorf("Resolve through a junction = %v, want ErrOutsideWorkspace", err)
	}
}

// A junction that stays inside the workspace is legitimate and must work.
func TestResolveAllowsAnInternalJunction(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions only exist on Windows")
	}
	root := newFixture(t)
	g := newGuard(t, root, "")
	link := filepath.Join(root, "alias")
	if err := exec.Command("cmd", "/c", "mklink", "/J", link, filepath.Join(root, "src")).Run(); err != nil {
		t.Skipf("this machine cannot create a junction: %v", err)
	}
	if _, err := g.Resolve("alias/main.go"); err != nil {
		t.Errorf("Resolve through an internal junction: %v", err)
	}
}

// Win32 ignores trailing dots and spaces in a path component, so ".git." opens
// ".git". The protected-path test has to see the name that will be opened.
func TestResolveRefusesTrailingDotsAndSpacesOnProtectedNames(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	for _, rel := range []string{".git./config", ".git /config", ".GIT./config", ".git. /config"} {
		_, err := g.Resolve(rel)
		if err == nil {
			t.Errorf("Resolve(%q) succeeded; the protected name is reachable", rel)
			continue
		}
		if !errors.Is(err, ErrProtectedPath) && !errors.Is(err, ErrNotFound) {
			t.Errorf("Resolve(%q) = %v, want protected or not found", rel, err)
		}
	}
}

// The same trick against the state directory must not reach the master key.
func TestResolveRefusesTrailingDotsOnTheStateDirectory(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, ".state")
	mustMkdir(t, state)
	mustWrite(t, filepath.Join(state, "secret.key"), "MASTERKEY\n")
	g := newGuard(t, root, state)

	for _, rel := range []string{".state./secret.key", ".state /secret.key"} {
		_, err := g.Resolve(rel)
		if err == nil {
			t.Errorf("Resolve(%q) succeeded; the state directory is reachable", rel)
			continue
		}
		if !errors.Is(err, ErrProtectedPath) && !errors.Is(err, ErrNotFound) {
			t.Errorf("Resolve(%q) = %v, want protected or not found", rel, err)
		}
	}
}

// A cycle of links must fail rather than spin.
func TestResolveRefusesALinkCycle(t *testing.T) {
	root := newFixture(t)
	g := newGuard(t, root, "")
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	if err := os.Symlink(b, a); err != nil {
		t.Skipf("this platform cannot create symlinks: %v", err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Skipf("this platform cannot create symlinks: %v", err)
	}
	if _, err := g.Resolve("a"); err == nil {
		t.Error("Resolve through a link cycle succeeded")
	}
}
