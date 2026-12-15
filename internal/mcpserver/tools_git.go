package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/cmdrisk"
	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The read-only git tools run under `read`. git_exec runs under `write` for
// a change to the working tree and under `push` for anything that reaches a
// remote, which is why the subcommand is classified before the permission is
// checked.

func (s *Server) registerGitTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "git_status",
		Title: "Git status",
		Description: "Report a workspace's current branch, upstream and the files that are staged, modified or untracked. " +
			"Use it before and after a change to see what the working tree looks like. Nothing is modified.",
		Annotations: readOnlyAnnotations("Git status"),
	}, s.handleGitStatus)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "git_diff",
		Title: "Git diff",
		Description: "Show the uncommitted changes in a workspace as a unified diff, optionally for one path or for the staged changes. " +
			"A large diff is truncated and the result says so. Nothing is modified.",
		Annotations: readOnlyAnnotations("Git diff"),
	}, s.handleGitDiff)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "git_log",
		Title:       "Git log",
		Description: "List the recent commits of a workspace with their hash, author, date and subject, newest first. Nothing is modified.",
		Annotations: readOnlyAnnotations("Git log"),
	}, s.handleGitLog)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "git_exec",
		Title: "Run a git command",
		Description: "Run a git subcommand in a workspace, given as an argument list rather than a shell string, so nothing can be injected through it. " +
			"A subcommand that changes the working tree needs the write permission and one that reaches a remote needs push; " +
			"both are confirmed by the owner in the Cyrene Bridge panel before they run. " +
			"Prefer git_status, git_diff and git_log for inspection: they need only read.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Run a git command",
			ReadOnlyHint:    false,
			DestructiveHint: new(true),
			OpenWorldHint:   new(true),
			IdempotentHint:  false,
		},
	}, s.handleGitExec)
}

// maxGitOutput bounds what a git command returns. A diff or a log is already
// truncated by the caller; this is the backstop for git_exec.
const maxGitOutput = 256 << 10

type gitStatusInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
}

func (s *Server) handleGitStatus(ctx context.Context, req *mcp.CallToolRequest, in gitStatusInput) (*mcp.CallToolResult, any, error) {
	const tool = "git_status"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	branch, err := runGit(ctx, g.Root(), "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "not a repository", "rejected")
		return toolError(tool, errors.New("this workspace is not a git repository")), nil, nil
	}
	out, err := runGit(ctx, g.Root(), "status", "--porcelain=v1", "--branch")
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "git status failed", "error")
		return toolError(tool, fmt.Errorf("git status failed: %w", err)), nil, nil
	}
	s.audit(ctx, connID, in.Project, tool, "branch="+strings.TrimSpace(branch), "executed")
	return jsonResult(parseGitStatus(strings.TrimSpace(branch), out), false), nil, nil
}

type gitStatusReport struct {
	Branch    string   `json:"branch"`
	Upstream  string   `json:"upstream,omitempty"`
	Ahead     int      `json:"ahead,omitempty"`
	Behind    int      `json:"behind,omitempty"`
	Staged    []string `json:"staged"`
	Modified  []string `json:"modified"`
	Untracked []string `json:"untracked"`
	// Clean says there is nothing to report, so a model does not have to
	// compare three empty arrays.
	Clean bool `json:"clean"`
}

// parseGitStatus turns `git status --porcelain=v1 --branch` into a report.
func parseGitStatus(branch, out string) gitStatusReport {
	r := gitStatusReport{Branch: branch, Staged: []string{}, Modified: []string{}, Untracked: []string{}}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			// "## main...origin/main [ahead 1, behind 2]"
			header := strings.TrimPrefix(line, "## ")
			if i := strings.Index(header, "..."); i >= 0 {
				rest := header[i+3:]
				if j := strings.IndexByte(rest, ' '); j >= 0 {
					r.Upstream = rest[:j]
					rest = rest[j:]
				} else {
					r.Upstream = rest
					rest = ""
				}
				r.Ahead, r.Behind = parseAheadBehind(rest)
			}
			continue
		}
		if len(line) < 3 {
			continue
		}
		x, y := line[0], line[1]
		path := strings.TrimSpace(line[3:])
		// A rename shows as "old -> new"; the new name is the one that exists.
		if i := strings.Index(path, " -> "); i >= 0 {
			path = path[i+4:]
		}
		switch {
		case x == '?' && y == '?':
			r.Untracked = append(r.Untracked, path)
		default:
			if x != ' ' && x != '?' {
				r.Staged = append(r.Staged, path)
			}
			if y != ' ' && y != '?' {
				r.Modified = append(r.Modified, path)
			}
		}
	}
	r.Clean = len(r.Staged) == 0 && len(r.Modified) == 0 && len(r.Untracked) == 0
	return r
}

func parseAheadBehind(s string) (ahead, behind int) {
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		switch {
		case strings.HasPrefix(part, "ahead "):
			fmt.Sscanf(part, "ahead %d", &ahead)
		case strings.HasPrefix(part, "behind "):
			fmt.Sscanf(part, "behind %d", &behind)
		}
	}
	return ahead, behind
}

type gitDiffInput struct {
	Project  string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Path     string `json:"path,omitempty" jsonschema:"show only this path, relative to the workspace root"`
	Staged   bool   `json:"staged,omitempty" jsonschema:"show the staged changes instead of the unstaged ones"`
	MaxBytes int    `json:"max_bytes,omitempty" jsonschema:"truncate the diff at this many bytes; defaults to 64 KiB"`
}

func (s *Server) handleGitDiff(ctx context.Context, req *mcp.CallToolRequest, in gitDiffInput) (*mcp.CallToolResult, any, error) {
	const tool = "git_diff"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	args := []string{"diff", "--no-color", "--no-ext-diff"}
	if in.Staged {
		args = append(args, "--cached")
	}
	if p := strings.TrimSpace(in.Path); p != "" {
		// The path is resolved by the guard, so it cannot name anything outside
		// the workspace, and git is given a relative path rather than one it
		// could read as an option.
		abs, err := g.Resolve(p)
		if err != nil {
			s.audit(ctx, connID, in.Project, tool, "path="+p, "error")
			return toolError(tool, err), nil, nil
		}
		rel := relTo(g.Root(), abs)
		if rel == "." {
			rel = ""
		}
		if rel != "" {
			args = append(args, "--", rel)
		}
	}
	out, err := runGit(ctx, g.Root(), args...)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "git diff failed", "error")
		return toolError(tool, fmt.Errorf("git diff failed: %w", err)), nil, nil
	}
	limit := in.MaxBytes
	if limit <= 0 || limit > maxDiffBytes {
		limit = maxDiffBytes
	}
	truncated := len(out) > limit
	if truncated {
		out = out[:limit]
	}
	s.audit(ctx, connID, in.Project, tool, fmt.Sprintf("staged=%v bytes=%d", in.Staged, len(out)), "executed")
	return jsonResult(map[string]any{
		"diff": out, "truncated": truncated, "staged": in.Staged,
	}, false), nil, nil
}

type gitLogInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Limit   int    `json:"limit,omitempty" jsonschema:"how many commits to list, at most 100; defaults to 20"`
}

type gitCommit struct {
	Hash    string `json:"hash"`
	Author  string `json:"author"`
	Date    string `json:"date"`
	Subject string `json:"subject"`
}

func (s *Server) handleGitLog(ctx context.Context, req *mcp.CallToolRequest, in gitLogInput) (*mcp.CallToolResult, any, error) {
	const tool = "git_log"
	connID := connectionID(req)
	g, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	// A record separator that cannot appear in a subject keeps the parse
	// unambiguous whatever the commit messages contain.
	const sep = "\x1e"
	out, err := runGit(ctx, g.Root(), "log",
		fmt.Sprintf("-n%d", limit), "--pretty=format:%h"+sep+"%an"+sep+"%aI"+sep+"%s")
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "git log failed", "error")
		return toolError(tool, fmt.Errorf("git log failed: %w", err)), nil, nil
	}
	commits := []gitCommit{}
	for _, rec := range strings.Split(out, "\n") {
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, sep, 4)
		if len(parts) != 4 {
			continue
		}
		commits = append(commits, gitCommit{Hash: parts[0], Author: parts[1], Date: parts[2], Subject: parts[3]})
	}
	s.audit(ctx, connID, in.Project, tool, fmt.Sprintf("commits=%d", len(commits)), "executed")
	return jsonResult(map[string]any{"commits": commits, "count": len(commits)}, false), nil, nil
}

// gitSubcommands maps the subcommands git_exec may run to the permission each
// one needs.
//
// It is an allowlist rather than a denylist because a denylist could not be
// complete: git has around a hundred subcommands, several of which run an
// arbitrary program (bisect run, difftool, mergetool, gui, instaweb, daemon)
// or expand a repository-defined alias through a shell, and the ones that do
// are not the ones a name would suggest. Anything absent here is refused.
//
//   - read-only inspection needs `read` and cannot change anything.
//   - a change to the working tree or the index needs `write`.
//   - anything that reaches a remote, or that discards work in a way that
//     cannot be undone from the working tree, needs `push` — which is never
//     granted as allow, so every one of these is confirmed on its own card.
var gitSubcommands = map[string]string{
	// Inspection.
	"status": store.PermRead, "diff": store.PermRead, "log": store.PermRead,
	"show": store.PermRead, "blame": store.PermRead, "ls-files": store.PermRead,
	"ls-tree": store.PermRead, "cat-file": store.PermRead, "rev-parse": store.PermRead,
	"rev-list": store.PermRead, "describe": store.PermRead, "shortlog": store.PermRead,
	"grep": store.PermRead, "count-objects": store.PermRead, "symbolic-ref": store.PermRead,
	"for-each-ref": store.PermRead, "name-rev": store.PermRead, "merge-base": store.PermRead,
	"whatchanged": store.PermRead, "verify-commit": store.PermRead, "verify-tag": store.PermRead,
	"diff-tree": store.PermRead, "diff-index": store.PermRead, "diff-files": store.PermRead,
	"check-ignore": store.PermRead, "check-attr": store.PermRead, "ls-remote": store.PermPush,

	// Working tree and index.
	"add": store.PermWrite, "rm": store.PermWrite, "mv": store.PermWrite,
	"commit": store.PermWrite, "restore": store.PermWrite, "switch": store.PermWrite,
	"update-index": store.PermWrite, "read-tree": store.PermWrite,
	"write-tree": store.PermWrite, "hash-object": store.PermWrite,
	"mktree": store.PermWrite, "commit-tree": store.PermWrite,

	// History, refs and remotes: not undoable from the working tree.
	"push": store.PermPush, "fetch": store.PermPush, "pull": store.PermPush,
	"clone": store.PermPush, "remote": store.PermPush, "reset": store.PermPush,
	"rebase": store.PermPush, "clean": store.PermPush, "checkout": store.PermPush,
	"branch": store.PermPush, "tag": store.PermPush, "merge": store.PermPush,
	"cherry-pick": store.PermPush, "revert": store.PermPush, "am": store.PermPush,
	"apply": store.PermPush, "stash": store.PermPush, "reflog": store.PermPush,
	"gc": store.PermPush, "prune": store.PermPush, "repack": store.PermPush,
	"filter-branch": store.PermPush, "filter-repo": store.PermPush,
	"update-ref": store.PermPush, "replace": store.PermPush, "notes": store.PermPush,
	"submodule": store.PermPush, "worktree": store.PermPush, "config": store.PermPush,
	"bundle": store.PermPush, "archive": store.PermPush, "format-patch": store.PermPush,
	"send-email": store.PermPush, "svn": store.PermPush, "p4": store.PermPush,
	"credential": store.PermPush,
}

// blockedGitArgs are arguments that make git run something else or reach
// somewhere it should not, whatever the subcommand. git_exec takes an argv
// list, so a shell is never involved, but these would still let a caller
// escape the classification above or run a program git was configured with.
var blockedGitArgs = map[string]bool{
	"--upload-pack": true, "--receive-pack": true, "--exec": true,
	"-c": true, "--config": true, "--config-env": true, "-C": true,
	"--git-dir": true, "--work-tree": true, "--namespace": true,
	"--output": true, "-o": true, "--ext-diff": true, "--textconv": true,
	"--tool": true, "--tool-help": true, "--paginate": true,
	"--exec-path": true, "--html-path": true, "--man-path": true, "--info-path": true,
}

// blockedArgPrefixes are the same kinds of argument written with a value
// attached, which a map lookup on the whole argument would miss.
var blockedArgPrefixes = []string{
	"--upload-pack=", "--receive-pack=", "--exec=", "--output=", "--git-dir=",
	"--work-tree=", "--namespace=", "--config-env=", "--tool=", "--exec-path=",
}

type gitExecInput struct {
	Project string   `json:"project" jsonschema:"the workspace name from workspace_status"`
	Args    []string `json:"args" jsonschema:"the git subcommand and its arguments as a list, for example [\"commit\", \"-m\", \"message\"]; never a shell string"`
}

// classifyGit reports which permission a subcommand needs, and refuses
// anything that is not on the list.
func classifyGit(args []string) (sub string, perm string, err error) {
	if len(args) == 0 {
		return "", "", errors.New("args is required and must name a git subcommand")
	}
	for _, a := range args {
		if blockedGitArgs[a] {
			return "", "", fmt.Errorf("%q is not allowed: it would let the command run something else or reach outside the repository", a)
		}
		for _, p := range blockedArgPrefixes {
			if strings.HasPrefix(a, p) {
				return "", "", fmt.Errorf("%q is not allowed", a)
			}
		}
		// "-c" with a value attached, e.g. -ccore.fsmonitor=evil.
		if strings.HasPrefix(a, "-c") && len(a) > 2 && !strings.HasPrefix(a, "--") {
			return "", "", fmt.Errorf("%q is not allowed", a)
		}
	}
	sub = args[0]
	if strings.HasPrefix(sub, "-") {
		return "", "", fmt.Errorf("the first argument must be a git subcommand, not an option (%q)", sub)
	}
	perm, ok := gitSubcommands[sub]
	if !ok {
		return "", "", fmt.Errorf(
			"git %q is not available through this tool. Only the subcommands that change files, "+
				"inspect the repository or talk to a remote are allowed; anything that runs a program "+
				"(bisect, difftool, mergetool, gui, daemon) or expands a repository alias is not. "+
				"Use git_status, git_diff and git_log to inspect the repository.", sub)
	}
	return sub, perm, nil
}

// pathTakingOptions are the options whose value is a path git reads or writes.
// The value is checked against the guard, because a subcommand classified as
// read must not become a way to read a file outside the workspace:
// `git diff --no-index -- /etc/passwd README.md` dumps the first file's
// content with only a read grant.
var pathTakingOptions = map[string]bool{
	"--output": true, "--output-directory": true, "-o": true,
	"--src-prefix": true, "--dst-prefix": true, "--prefix": true,
	"--git-dir": true, "--work-tree": true, "--template": true,
	"--index": true, "--exclude": true, "--pathspec-from-file": true,
}

// validateGitPaths refuses any argument that names a path outside the
// workspace, and any option that would send output somewhere else.
//
// The read tools resolve every path through the guard; git_exec has to do the
// same, or the subcommand classification is the only thing standing between a
// read grant and any file the bridge process can open.
func validateGitPaths(g *workspace.Guard, args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		// An option with its value attached: --output-directory=/elsewhere.
		if eq := strings.IndexByte(a, '='); eq > 0 && strings.HasPrefix(a, "--") {
			name := a[:eq]
			if pathTakingOptions[name] {
				return fmt.Errorf("%s is not allowed: git must not read or write outside the workspace", name)
			}
		}
		if pathTakingOptions[a] {
			return fmt.Errorf("%s is not allowed: git must not read or write outside the workspace", a)
		}
		if a == "--" {
			// Everything after this is a path, whatever the subcommand meant.
			for _, p := range args[i+1:] {
				if err := checkGitPath(g, p); err != nil {
					return err
				}
			}
			return nil
		}
		// A bare argument that looks like a path rather than an option, a
		// revision or a ref name. Anything with a separator or a drive letter
		// is treated as a path and resolved, which refuses it when it points
		// outside.
		if !strings.HasPrefix(a, "-") && looksLikePath(a) {
			if err := checkGitPath(g, a); err != nil {
				return err
			}
		}
	}
	return nil
}

// looksLikePath reports whether an argument names a filesystem path rather
// than a revision, a ref or a pattern. A path with no separator and no drive
// letter is indistinguishable from a ref name, so it is left to git.
func looksLikePath(a string) bool {
	return strings.ContainsAny(a, `/\`) ||
		(len(a) > 1 && a[1] == ':') ||
		strings.HasPrefix(a, "..")
}

// checkGitPath resolves one argument against the guard. A path that does not
// exist is allowed only when it stays lexically inside the workspace, because
// a write may be creating it.
func checkGitPath(g *workspace.Guard, p string) error {
	if p == "" {
		return nil
	}
	if _, err := g.Resolve(p); err != nil {
		if errors.Is(err, workspace.ErrNotFound) {
			// A path that is about to be created: its parent has to be inside
			// the workspace, which resolveForCreate checks.
			if _, cerr := resolveForCreate(g, p); cerr != nil {
				return fmt.Errorf("%q is outside the workspace", p)
			}
			return nil
		}
		return fmt.Errorf("%q is not usable here: %w", p, err)
	}
	return nil
}

func (s *Server) handleGitExec(ctx context.Context, req *mcp.CallToolRequest, in gitExecInput) (*mcp.CallToolResult, any, error) {
	const tool = "git_exec"
	connID := connectionID(req)
	sub, permKey, err := classifyGit(in.Args)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "rejected", "rejected")
		return toolError(tool, err), nil, nil
	}
	g, err := s.checkGate(ctx, connID, in.Project, permKey, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "sub="+sub, "denied")
		return toolError(tool, err), nil, nil
	}
	// The subcommand classification says what permission is needed; it says
	// nothing about where the arguments point. A read-classified subcommand
	// must not become a way to read a file outside the workspace.
	if err := validateGitPaths(g.guard, in.Args); err != nil {
		s.audit(ctx, connID, in.Project, tool, "sub="+sub+" path rejected", "rejected")
		return toolError(tool, err), nil, nil
	}

	// In Unattended mode (Scheme A), auto-allow all git operations and
	// non-forced pushes to `agent/*` branches; keep main/master and forced
	// pushes gated by approval.
	unattendedAuto := false
	if s.UnattendedMode() {
		if sub != "push" || cmdrisk.IsSafeAgentBranchPush("git "+strings.Join(in.Args, " ")) {
			unattendedAuto = true
		}
	}

	if g.decision == policy.Allow || unattendedAuto {
		out, err := execGit(ctx, g.guard.Root(), in.Args)
		if err != nil {
			if unattendedAuto {
				s.recordUnattendedCommand(true)
			}
			s.auditRisk(ctx, connID, in.Project, tool, permKey, "high", "sub="+sub, "error", "")
			return toolError(tool, err), nil, nil
		}
		if unattendedAuto {
			s.recordUnattendedCommand(out.ExitCode != 0)
		}
		s.auditRisk(ctx, connID, in.Project, tool, permKey, "high", "sub="+sub, "executed", "")
		return jsonResult(out, false), nil, nil
	}

	res, err := s.requestApproval(ctx, connID, in.Project, g, approvalRequest{
		Action:  tool,
		PermKey: permKey,
		Risk:    "high",
		Targets: []string{"."},
		Payload: gitExecPayload{Args: in.Args},
		Command: "git " + strings.Join(in.Args, " "),
		Cwd:     ".",
		Impact:  fmt.Sprintf("runs git %s in %s", sub, in.Project),
		// A push is the one thing here that cannot be undone from the working
		// tree, so it never offers allow_all.
		Options: gitExecOptions(permKey),
	})
	if err != nil {
		return toolError(tool, err), nil, nil
	}
	return res, nil, nil
}

func gitExecOptions(permKey string) []string {
	if permKey == store.PermPush {
		return []string{store.ApprovalAllowOnce, store.ApprovalDeny}
	}
	return []string{store.ApprovalAllowOnce, store.ApprovalAllowAll, store.ApprovalDeny}
}

type gitExecPayload struct {
	Args []string `json:"args"`
}

// gitExecResult is what a git command returns.
type gitExecResult struct {
	Args     []string `json:"args"`
	ExitCode int      `json:"exit_code"`
	Stdout   string   `json:"stdout"`
	Stderr   string   `json:"stderr,omitempty"`
	// Truncated says the output was cut at maxGitOutput, so a model does not
	// read a partial result as a complete one.
	Truncated bool `json:"truncated,omitempty"`
	// TimedOut says the command was still running when the budget ran out, so
	// a zero exit code does not mean it finished.
	TimedOut bool `json:"timed_out,omitempty"`
}

// gitExecTimeout bounds one git_exec call. The foreground budget for a tool
// call is 45 seconds; a command that hangs must not hold the response open
// until Cloudflare gives up at 125.
const gitExecTimeout = 30 * time.Second

func execGit(ctx context.Context, dir string, args []string) (gitExecResult, error) {
	out, err := runGitFull(ctx, dir, args...)
	res := gitExecResult{
		Args: args, Stdout: out.Stdout, Stderr: out.Stderr,
		ExitCode: out.ExitCode, Truncated: out.Truncated, TimedOut: out.TimedOut,
	}
	if err != nil && out.ExitCode == 0 {
		// A failure that is not a non-zero exit: git could not be run at all.
		return res, fmt.Errorf("git could not be run: %w", err)
	}
	return res, nil
}

func runGitExec(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p gitExecPayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	// The classification runs again here: an approved request is permission to
	// run what was shown on the card, not to run whatever the record now says.
	// The permission it was classified under has to match the one the request
	// was created with, or a row whose key says write could run a push.
	_, perm, err := classifyGit(p.Args)
	if err != nil {
		return nil, err
	}
	if perm != a.PermissionKey {
		return nil, fmt.Errorf("the stored request was classified as %q but its arguments now need %q",
			a.PermissionKey, perm)
	}
	// The arguments are checked against the guard again here, not just
	// classified: an approved request is permission to run what the card
	// showed, against the workspace as it is now.
	if err := validateGitPaths(g.guard, p.Args); err != nil {
		return nil, err
	}
	out, err := execGit(ctx, g.guard.Root(), p.Args)
	if err != nil {
		return nil, err
	}
	return jsonResult(out, false), nil
}

// cappedWriter keeps the first limit bytes and counts the rest, so a command
// that produces gigabytes cannot exhaust memory before the result is
// truncated. Truncating afterwards would still buffer everything.
type cappedWriter struct {
	buf       strings.Builder
	limit     int
	dropped   int64
	truncated bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	room := w.limit - w.buf.Len()
	if room <= 0 {
		w.dropped += int64(len(p))
		w.truncated = true
		return len(p), nil
	}
	if len(p) > room {
		w.buf.Write(p[:room])
		w.dropped += int64(len(p) - room)
		w.truncated = true
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

// runGitFull runs git and returns its exit code and streams rather than
// treating a non-zero exit as an error. A command that fails is information
// the model can act on, not a broken tool.
//
// It carries its own timeout, because the request context belongs to the tool
// call and a command that hangs would otherwise hold the response open until
// Cloudflare gives up.
func runGitFull(ctx context.Context, dir string, args ...string) (struct {
	Stdout    string
	Stderr    string
	ExitCode  int
	Truncated bool
	TimedOut  bool
}, error) {
	ctx, cancel := context.WithTimeout(ctx, gitExecTimeout)
	defer cancel()

	stdout := &cappedWriter{limit: maxGitOutput}
	stderr := &cappedWriter{limit: maxGitOutput}
	cmd := exec.CommandContext(ctx, "git", hardenedGitArgsFor(isNetworkGitSubcommand(args), args...)...)
	cmd.Dir = dir
	cmd.Env = minimalGitEnv()
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
			err = nil
		}
	}
	return struct {
		Stdout    string
		Stderr    string
		ExitCode  int
		Truncated bool
		TimedOut  bool
	}{stdout.buf.String(), stderr.buf.String(), code, stdout.truncated || stderr.truncated,
		errors.Is(ctx.Err(), context.DeadlineExceeded)}, err
}

// runGitExec is the action-table entry for an approved git command.
