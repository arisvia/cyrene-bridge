package mcpserver

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadGlobalRules(t *testing.T) {
	dir := t.TempDir()
	if got := loadGlobalRules(dir); got != "" {
		t.Fatalf("missing RULES.md should return empty, got %q", got)
	}
	content := "\uFEFF# Global Rules\n- Always run tests.\n"
	if err := os.WriteFile(filepath.Join(dir, "RULES.md"), []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got := loadGlobalRules(dir)
	if got != "# Global Rules\n- Always run tests." {
		t.Fatalf("loadGlobalRules = %q", got)
	}
}

func TestLoadGlobalRulesTruncatesLargeFile(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("a", maxGlobalRulesBytes+100)
	if err := os.WriteFile(filepath.Join(dir, "RULES.md"), []byte(big), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got := loadGlobalRules(dir)
	if !strings.HasSuffix(got, "...[truncated at 32 KiB]") {
		t.Fatalf("expected truncation notice, got tail %q", got[len(got)-40:])
	}
}

func TestDiscoverWorkspaceRulesAndSkills(t *testing.T) {
	ws := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	mustWrite("AGENTS.md", "# Agents")
	mustWrite("RULES.md", "# Rules")
	mustWrite(".agents/rules/b-style.md", "# B")
	mustWrite(".agents/rules/a-git.md", "# A")
	mustWrite(".agents/rules/ignore.txt", "not markdown")
	mustWrite(".agents/skills/release/SKILL.md", "---\nname: release-helper\ndescription: \"Automates releases\"\n---\n# Body\n")
	mustWrite(".agents/skills/lint/SKILL.md", "# No frontmatter\n")

	gotRules := discoverWorkspaceRules(ws)
	wantRules := []string{
		"AGENTS.md",
		"RULES.md",
		".agents/rules/a-git.md",
		".agents/rules/b-style.md",
	}
	if !reflect.DeepEqual(gotRules, wantRules) {
		t.Fatalf("discoverWorkspaceRules = %v, want %v", gotRules, wantRules)
	}

	gotSkills := discoverWorkspaceSkills(ws)
	wantSkills := []skillSummary{
		{Name: "lint", Description: "", Path: ".agents/skills/lint/SKILL.md"},
		{Name: "release-helper", Description: "Automates releases", Path: ".agents/skills/release/SKILL.md"},
	}
	if !reflect.DeepEqual(gotSkills, wantSkills) {
		t.Fatalf("discoverWorkspaceSkills = %+v, want %+v", gotSkills, wantSkills)
	}
}
