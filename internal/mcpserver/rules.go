package mcpserver

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxGlobalRulesBytes = 32 * 1024
	maxSkillHeaderBytes = 4 * 1024
	maxDiscoveredSkills = 50
	maxDiscoveredRules  = 50
)

type skillSummary struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Path        string `json:"path"`
}

// loadGlobalRules reads <data-dir>/RULES.md on demand so edits take effect on
// the next workspace_status call without restarting the bridge.
func loadGlobalRules(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	f, err := os.Open(filepath.Join(dataDir, "RULES.md"))
	if err != nil {
		return ""
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxGlobalRulesBytes+1))
	if err != nil {
		return ""
	}
	truncated := len(raw) > maxGlobalRulesBytes
	if truncated {
		raw = raw[:maxGlobalRulesBytes]
	}
	text := strings.TrimSpace(strings.TrimPrefix(string(raw), "\uFEFF"))
	if text == "" {
		return ""
	}
	if truncated {
		text += "\n...[truncated at 32 KiB]"
	}
	return text
}

// discoverWorkspaceRules scans a workspace for root rule files (AGENTS.md,
// GEMINI.md, RULES.md) and scoped rules under .agents/rules/*.md (or
// .agent/rules/*.md). Returns relative POSIX paths sorted deterministically.
func discoverWorkspaceRules(wsPath string) []string {
	var rules []string
	seen := make(map[string]struct{})
	add := func(rel string) {
		if len(rules) >= maxDiscoveredRules {
			return
		}
		if _, ok := seen[rel]; ok {
			return
		}
		seen[rel] = struct{}{}
		rules = append(rules, rel)
	}

	for _, name := range []string{"AGENTS.md", "GEMINI.md", "RULES.md"} {
		if isRegularFileNoSymlink(filepath.Join(wsPath, name)) {
			add(name)
		}
	}

	for _, dotDir := range []string{".agents", ".agent"} {
		rulesDir := filepath.Join(wsPath, dotDir, "rules")
		entries, err := os.ReadDir(rulesDir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			if strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, n := range names {
			add(dotDir + "/rules/" + n)
		}
	}
	return rules
}

// discoverWorkspaceSkills scans .agents/skills/<name>/SKILL.md (and
// .agent/skills/<name>/SKILL.md) and extracts optional YAML frontmatter name
// and description so the model can load matching skills on demand.
func discoverWorkspaceSkills(wsPath string) []skillSummary {
	var skills []skillSummary
	seen := make(map[string]struct{})

	for _, dotDir := range []string{".agents", ".agent"} {
		skillsDir := filepath.Join(wsPath, dotDir, "skills")
		entries, err := os.ReadDir(skillsDir)
		if err != nil {
			continue
		}
		var dirs []string
		for _, e := range entries {
			if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			dirs = append(dirs, e.Name())
		}
		sort.Strings(dirs)
		for _, dirName := range dirs {
			if len(skills) >= maxDiscoveredSkills {
				return skills
			}
			skillFile := filepath.Join(skillsDir, dirName, "SKILL.md")
			if !isRegularFileNoSymlink(skillFile) {
				continue
			}
			name, desc := parseSkillFrontmatter(skillFile)
			if name == "" {
				name = dirName
			}
			key := strings.ToLower(name)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			skills = append(skills, skillSummary{
				Name:        name,
				Description: desc,
				Path:        dotDir + "/skills/" + dirName + "/SKILL.md",
			})
		}
	}
	return skills
}

func isRegularFileNoSymlink(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

// parseSkillFrontmatter reads name and description from leading YAML
// frontmatter ("---\n...\n---") in SKILL.md. Missing or malformed frontmatter
// is ignored gracefully.
func parseSkillFrontmatter(path string) (name, description string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxSkillHeaderBytes))
	if err != nil {
		return "", ""
	}
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return "", ""
	}
	rest := text[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", ""
	}
	header := rest[:end]
	for _, line := range strings.Split(header, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(line[:colon]))
		v := strings.TrimSpace(line[colon+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		switch k {
		case "name":
			if name == "" {
				name = v
			}
		case "description":
			if description == "" {
				description = v
			}
		}
	}
	return name, description
}
