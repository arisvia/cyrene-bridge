package panel

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
)

const (
	panelGitTimeout      = 3 * time.Second
	panelGitQuickTimeout = 1500 * time.Millisecond
)

// GitCommit is a compact commit record shown in the panel's Git card.
type GitCommit struct {
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
	Author  string `json:"author"`
	RelDate string `json:"rel_date"`
	Date    string `json:"date"`
}

// GitSummary is the response for GET /api/git/summary.
type GitSummary struct {
	WorkspaceID string      `json:"workspace_id"`
	IsRepo      bool        `json:"is_repo"`
	Branch      string      `json:"branch,omitempty"`
	Upstream    string      `json:"upstream,omitempty"`
	Ahead       int         `json:"ahead"`
	Behind      int         `json:"behind"`
	Staged      []string    `json:"staged"`
	Modified    []string    `json:"modified"`
	Untracked   []string    `json:"untracked"`
	DirtyCount  int         `json:"dirty_count"`
	Commits     []GitCommit `json:"commits"`
}

type workspaceWithGit struct {
	store.Workspace
	GitRepo   bool   `json:"git_repo"`
	GitBranch string `json:"git_branch,omitempty"`
	GitDirty  int    `json:"git_dirty"`
}

func panelHardenedGitArgs(args ...string) []string {
	prefix := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.hooksPath=",
		"-c", "core.sshCommand=false",
		"-c", "core.pager=cat",
		"-c", "core.editor=false",
		"-c", "core.askPass=",
		"-c", "diff.external=",
		"-c", "credential.helper=",
		"-c", "protocol.allow=never",
	}
	return append(prefix, args...)
}

func panelMinimalGitEnv() []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}
	for _, k := range []string{"SYSTEMROOT", "SystemRoot", "TEMP", "TMP", "TMPDIR"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func runPanelGit(ctx context.Context, dir string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", panelHardenedGitArgs(args...)...)
	cmd.Dir = dir
	cmd.Env = panelMinimalGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}

func parsePorcelainV2(raw string) (branch, upstream string, ahead, behind int, staged, modified, untracked []string) {
	staged = []string{}
	modified = []string{}
	untracked = []string{}
	var oid string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# ") {
			switch {
			case strings.HasPrefix(line, "# branch.oid "):
				oid = strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
			case strings.HasPrefix(line, "# branch.head "):
				branch = strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
			case strings.HasPrefix(line, "# branch.upstream "):
				upstream = strings.TrimSpace(strings.TrimPrefix(line, "# branch.upstream "))
			case strings.HasPrefix(line, "# branch.ab "):
				parts := strings.Fields(strings.TrimPrefix(line, "# branch.ab "))
				for _, p := range parts {
					if strings.HasPrefix(p, "+") {
						ahead, _ = strconv.Atoi(p[1:])
					} else if strings.HasPrefix(p, "-") {
						behind, _ = strconv.Atoi(p[1:])
					}
				}
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "? "):
			untracked = append(untracked, strings.TrimPrefix(line, "? "))
		case strings.HasPrefix(line, "1 "):
			fields := strings.SplitN(line, " ", 9)
			if len(fields) >= 9 {
				xy := fields[1]
				path := fields[8]
				if len(xy) >= 2 {
					if xy[0] != '.' {
						staged = append(staged, path)
					}
					if xy[1] != '.' {
						modified = append(modified, path)
					}
				}
			}
		case strings.HasPrefix(line, "2 "):
			fields := strings.SplitN(line, " ", 10)
			if len(fields) >= 10 {
				xy := fields[1]
				pathPart := fields[9]
				if idx := strings.IndexByte(pathPart, '\t'); idx >= 0 {
					pathPart = pathPart[:idx]
				}
				if len(xy) >= 2 {
					if xy[0] != '.' {
						staged = append(staged, pathPart)
					}
					if xy[1] != '.' {
						modified = append(modified, pathPart)
					}
				}
			}
		case strings.HasPrefix(line, "u "):
			fields := strings.SplitN(line, " ", 11)
			if len(fields) >= 11 {
				modified = append(modified, fields[10])
			}
		}
	}
	if branch == "(detached)" && len(oid) >= 7 {
		branch = oid[:7]
	}
	return branch, upstream, ahead, behind, staged, modified, untracked
}

func workspaceGitQuick(ctx context.Context, dir string) (branch string, dirty int, isRepo bool) {
	raw, err := runPanelGit(ctx, dir, panelGitQuickTimeout, "status", "--porcelain=v2", "--branch")
	if err != nil {
		return "", 0, false
	}
	b, _, _, _, staged, modified, untracked := parsePorcelainV2(raw)
	seen := map[string]struct{}{}
	for _, p := range staged {
		seen[p] = struct{}{}
	}
	for _, p := range modified {
		seen[p] = struct{}{}
	}
	for _, p := range untracked {
		seen[p] = struct{}{}
	}
	return b, len(seen), true
}

func enrichWorkspacesWithGit(ctx context.Context, list []store.Workspace) []workspaceWithGit {
	out := make([]workspaceWithGit, len(list))
	var wg sync.WaitGroup
	for i, ws := range list {
		out[i] = workspaceWithGit{Workspace: ws}
		wg.Add(1)
		go func(idx int, dir string) {
			defer wg.Done()
			branch, dirty, ok := workspaceGitQuick(ctx, dir)
			out[idx].GitRepo = ok
			out[idx].GitBranch = branch
			out[idx].GitDirty = dirty
		}(i, ws.Path)
	}
	wg.Wait()
	return out
}

func (p *Server) handleGitSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))

	var ws store.Workspace
	if wsID == "" {
		list, lerr := p.store.ListWorkspaces(ctx)
		if lerr != nil || len(list) == 0 {
			fail(w, http.StatusNotFound, "no_workspace", "no workspace registered")
			return
		}
		ws = list[0]
		for _, item := range list {
			if item.IsDefault {
				ws = item
				break
			}
		}
	} else {
		found, ferr := p.store.GetWorkspace(ctx, wsID)
		if ferr != nil || found == nil {
			fail(w, http.StatusNotFound, "unknown_workspace", "unknown workspace")
			return
		}
		ws = *found
	}

	summary := GitSummary{
		WorkspaceID: ws.ID,
		Staged:      []string{},
		Modified:    []string{},
		Untracked:   []string{},
		Commits:     []GitCommit{},
	}

	raw, err := runPanelGit(ctx, ws.Path, panelGitTimeout, "status", "--porcelain=v2", "--branch")
	if err != nil {
		util.WriteJSON(w, http.StatusOK, summary)
		return
	}
	summary.IsRepo = true
	b, up, ahead, behind, staged, modified, untracked := parsePorcelainV2(raw)
	summary.Branch = b
	summary.Upstream = up
	summary.Ahead = ahead
	summary.Behind = behind
	summary.Staged = staged
	summary.Modified = modified
	summary.Untracked = untracked

	seen := map[string]struct{}{}
	for _, f := range staged {
		seen[f] = struct{}{}
	}
	for _, f := range modified {
		seen[f] = struct{}{}
	}
	for _, f := range untracked {
		seen[f] = struct{}{}
	}
	summary.DirtyCount = len(seen)

	if logRaw, lerr := runPanelGit(ctx, ws.Path, panelGitTimeout,
		"log", "-n", "10", "--format=%h%x1f%s%x1f%an%x1f%cr%x1f%aI"); lerr == nil {
		for _, line := range strings.Split(strings.ReplaceAll(logRaw, "\r\n", "\n"), "\n") {
			if line == "" {
				continue
			}
			parts := strings.Split(line, "\x1f")
			if len(parts) < 5 {
				continue
			}
			summary.Commits = append(summary.Commits, GitCommit{
				Hash:    parts[0],
				Subject: parts[1],
				Author:  parts[2],
				RelDate: parts[3],
				Date:    parts[4],
			})
		}
	}

	util.WriteJSON(w, http.StatusOK, summary)
}
