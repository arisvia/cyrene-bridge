package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeWorkspaceRejectsBadIDs(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"", "..", "a/b", "A B", "-lead", strings.Repeat("x", 65)} {
		if _, err := normalizeWorkspace(id, dir, filepath.Join(dir, "state")); err == nil {
			t.Errorf("id %q was accepted", id)
		}
	}
}

// Uppercase input is normalised rather than rejected, so the stored id is
// always what the tool layer expects.
func TestNormalizeWorkspaceLowercasesID(t *testing.T) {
	dir := t.TempDir()
	ws, err := normalizeWorkspace("MyProject", dir, filepath.Join(dir, "state"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ws.ID != "myproject" {
		t.Errorf("ID = %q, want myproject", ws.ID)
	}
}

func TestNormalizeWorkspaceAcceptsProjectDir(t *testing.T) {
	dir := t.TempDir()
	ws, err := normalizeWorkspace("my-project_1", dir, filepath.Join(dir, "state"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ws.ID != "my-project_1" {
		t.Errorf("ID = %q", ws.ID)
	}
	if !filepath.IsAbs(ws.Path) {
		t.Errorf("Path %q is not absolute", ws.Path)
	}
}

func TestNormalizeWorkspaceRejectsStateDir(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := normalizeWorkspace("state", state, state); err == nil {
		t.Error("the state directory itself was accepted as a workspace")
	}
	if _, err := normalizeWorkspace("inside", state, state); err == nil {
		t.Error("a directory inside the state directory was accepted")
	}
}

func TestNormalizeWorkspaceRejectsNonExistentAndFiles(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	if _, err := normalizeWorkspace("missing", filepath.Join(root, "nope"), state); err == nil {
		t.Error("a non-existent path was accepted")
	}
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := normalizeWorkspace("file", file, state); err == nil {
		t.Error("a regular file was accepted")
	}
}

// The old check compared for equality, so C:\Windows\System32 slipped through.
// These cases only run when the directory really exists on this machine.
func TestNormalizeWorkspaceRejectsSystemDirectories(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	for _, p := range []string{
		`C:\Windows`,
		`C:\Windows\System32`,
		`C:\Program Files`,
		`C:\Program Files\Common Files`,
		`C:\ProgramData`,
		`C:\`,
	} {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if _, err := normalizeWorkspace("sys", p, state); err == nil {
			t.Errorf("%s was accepted as a workspace", p)
		}
	}
}

func TestNormalizeWorkspaceRejectsUNCAndDevicePaths(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	for _, p := range []string{
		`\\attacker\share\repo`,
		`\\.\PhysicalDrive0`,
		`\\?\C:\Windows`,
		`//attacker/share/repo`,
	} {
		if _, err := normalizeWorkspace("unc", p, state); err == nil {
			t.Errorf("%q was accepted as a workspace", p)
		}
	}
}

func TestNormalizeWorkspaceRejectsHomeRoot(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory in this environment")
	}
	if _, err := normalizeWorkspace("home", home, filepath.Join(home, ".cyrene-bridge")); err == nil {
		t.Error("the home directory itself was accepted")
	}
}

func TestIsWithin(t *testing.T) {
	base := filepath.Join(t.TempDir(), "proj")
	cases := []struct {
		root, path string
		want       bool
	}{
		{base, base, true},
		{base, filepath.Join(base, "sub"), true},
		// The classic prefix mistake: C:\project must not count as inside C:\proj.
		{base, base + "ect", false},
		{base, filepath.Join(filepath.Dir(base), "other"), false},
		{base, filepath.Join(base, "..", "other"), false},
	}
	for _, tc := range cases {
		if got := isWithin(tc.root, tc.path); got != tc.want {
			t.Errorf("isWithin(%q, %q) = %v, want %v", tc.root, tc.path, got, tc.want)
		}
	}
}

func TestIsHex(t *testing.T) {
	if !isHex("0123456789abcdef") {
		t.Error("valid hex rejected")
	}
	for _, s := range []string{"", "g", "ABCDEF", "12 34", "12-34"} {
		if isHex(s) {
			t.Errorf("isHex(%q) = true, want false", s)
		}
	}
}
