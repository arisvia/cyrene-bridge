// Package mcpserver wires the go-sdk MCP server: one read-only tool that is
// gated by the policy engine, plus the Host allowlist that stands in for the
// SDK's disabled localhost protection.
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// protocolVersions is the explicit allowlist. Gemini's platform tops out at
// 2025-11-25, and including 2026-07-28 would advertise a version that forces
// stateless behaviour and that the platform rejects (docs/PROTOCOL.md §1).
var protocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

// Execution modes govern how much autonomy the agent has without manual approval.
const (
	ModeStandard   = "standard"
	ModeSOTA       = "sota"
	ModeUnattended = "unattended"

	DefaultUnattendedTTL  = 4 * time.Hour
	MaxUnattendedTTL      = 12 * time.Hour
	MaxUnattendedCommands = 120
	MaxUnattendedFailures = 6
)

// Server bundles the MCP server with its dependencies.
type Server struct {
	cfg    *config.Config
	store  *store.Store
	policy *policy.Engine
	mcp    *mcp.Server
	// events notifies the panel that something needs the owner. It is nil when
	// the bridge runs without a panel, which the tests use.
	events Publisher
	// notifier tells the owner outside the panel that a decision is waiting.
	// It is nil when the bridge runs without desktop notifications.
	notifier Notifier
	// actions carries out an approved request, keyed by the action name the
	// approval was created under. Execution lives in one place, after the
	// decision, so nothing runs before the owner has seen it.
	actions map[string]actionFunc
	// jobs holds the commands this process is running. A command outlives the
	// tool call that started it, so the registry is what lets command_status
	// and stop_command find it again.
	jobs *jobRegistry
	// loops refuses a model that repeats the same call. It is registered as
	// receiving middleware rather than inside the handlers, so a tool added
	// later is covered without anyone remembering to cover it.
	loops *loopGuard
	// runtimeEnv holds non-secret startup environment variables loaded from
	// <data-dir>/.env (separate from the panel's redacted secret env store).
	runtimeEnv map[string]string
	// Execution mode state (standard / sota / unattended with TTL & circuit breaker).
	modeMu               sync.Mutex
	execMode             string
	unattendedUntil      time.Time
	unattendedCmds       int
	unattendedFailStreak int
	nowFn                func() time.Time
}

// New builds the MCP server and registers tools.
func New(cfg *config.Config, s *store.Store, p *policy.Engine, version string) *Server {
	srv := &Server{
		cfg: cfg, store: s, policy: p,
		actions:  map[string]actionFunc{},
		jobs:     newJobRegistry(),
		loops:    newLoopGuard(),
		execMode: ModeStandard,
	}
	srv.mcp = mcp.NewServer(
		&mcp.Implementation{Name: "cyrene-bridge", Title: "Cyrene Bridge", Version: version},
		&mcp.ServerOptions{
			Instructions:              instructions,
			SupportedProtocolVersions: protocolVersions,
		},
	)
	srv.registerTools()
	srv.mcp.AddReceivingMiddleware(srv.loops.middleware(srv))
	srv.mcp.AddReceivingMiddleware(srv.activityMiddleware())
	return srv
}

// SetPublisher attaches the panel's event channel, so an approval request
// reaches the owner as soon as it is created rather than at the next poll.
func (s *Server) SetPublisher(p Publisher) { s.events = p }

// SetNotifier attaches the desktop notification path.
func (s *Server) SetNotifier(n Notifier) { s.notifier = n }

// SetRuntimeEnv configures startup-only runtime environment variables loaded
// from <data-dir>/.env. These are injected into child commands below the
// panel's secret env store and are never redacted or exposed in the panel UI.
func (s *Server) SetRuntimeEnv(vars map[string]string) {
	if len(vars) == 0 {
		s.runtimeEnv = nil
		return
	}
	cp := make(map[string]string, len(vars))
	for k, v := range vars {
		cp[k] = v
	}
	s.runtimeEnv = cp
}

func (s *Server) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// ExecutionMode returns the active execution mode ("standard", "sota", or
// "unattended") and, for unattended mode, its expiry as a Unix timestamp.
// An expired unattended window automatically reverts to "standard".
func (s *Server) ExecutionMode() (string, int64) {
	s.modeMu.Lock()
	mode := s.execMode
	if mode == "" {
		mode = ModeStandard
	}
	expired := false
	var until int64
	if mode == ModeUnattended {
		if !s.unattendedUntil.IsZero() && s.now().After(s.unattendedUntil) {
			s.execMode = ModeStandard
			s.unattendedUntil = time.Time{}
			s.unattendedCmds = 0
			s.unattendedFailStreak = 0
			mode = ModeStandard
			expired = true
		} else if !s.unattendedUntil.IsZero() {
			until = s.unattendedUntil.Unix()
		}
	}
	s.modeMu.Unlock()
	if expired && s.events != nil {
		s.events.Publish("execution_mode", map[string]any{
			"mode":             ModeStandard,
			"sota_mode":        false,
			"unattended_until": int64(0),
			"reason":           "expired",
		})
	}
	return mode, until
}

// SetExecutionMode updates the active execution mode. For ModeUnattended, ttl
// is clamped to [DefaultUnattendedTTL if <=0, MaxUnattendedTTL].
func (s *Server) SetExecutionMode(mode string, ttl time.Duration) (string, int64) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case ModeSOTA:
		mode = ModeSOTA
	case ModeUnattended:
		mode = ModeUnattended
	default:
		mode = ModeStandard
	}
	s.modeMu.Lock()
	s.execMode = mode
	s.unattendedCmds = 0
	s.unattendedFailStreak = 0
	var until int64
	if mode == ModeUnattended {
		if ttl <= 0 {
			ttl = DefaultUnattendedTTL
		}
		if ttl > MaxUnattendedTTL {
			ttl = MaxUnattendedTTL
		}
		s.unattendedUntil = s.now().Add(ttl)
		until = s.unattendedUntil.Unix()
	} else {
		s.unattendedUntil = time.Time{}
	}
	s.modeMu.Unlock()
	return mode, until
}

// SOTAMode reports whether SOTA or Unattended autonomous mode is active.
func (s *Server) SOTAMode() bool {
	mode, _ := s.ExecutionMode()
	return mode == ModeSOTA || mode == ModeUnattended
}

// UnattendedMode reports whether time-boxed Unattended mode is active.
func (s *Server) UnattendedMode() bool {
	mode, _ := s.ExecutionMode()
	return mode == ModeUnattended
}

// UnattendedStats returns current command and failure-streak counters alongside
// their circuit-breaker ceilings for panel telemetry.
func (s *Server) UnattendedStats() (cmds, maxCmds, failStreak, maxFailStreak int) {
	s.modeMu.Lock()
	defer s.modeMu.Unlock()
	return s.unattendedCmds, MaxUnattendedCommands, s.unattendedFailStreak, MaxUnattendedFailures
}

// SetSOTAMode toggles SOTA autonomous mode at runtime (backward-compatible).
func (s *Server) SetSOTAMode(enabled bool) {
	if enabled {
		s.SetExecutionMode(ModeSOTA, 0)
	} else {
		s.SetExecutionMode(ModeStandard, 0)
	}
}

// recordUnattendedCommand tracks unattended command execution and trips the
// circuit breaker back to standard mode when safety ceilings are reached.
func (s *Server) recordUnattendedCommand(failed bool) (bool, string) {
	s.modeMu.Lock()
	if s.execMode != ModeUnattended {
		s.modeMu.Unlock()
		return false, ""
	}
	s.unattendedCmds++
	if failed {
		s.unattendedFailStreak++
	} else {
		s.unattendedFailStreak = 0
	}
	reason := ""
	if s.unattendedFailStreak >= MaxUnattendedFailures {
		reason = fmt.Sprintf("circuit_breaker: %d consecutive command failures", MaxUnattendedFailures)
	} else if s.unattendedCmds >= MaxUnattendedCommands {
		reason = fmt.Sprintf("circuit_breaker: %d unattended command limit reached", MaxUnattendedCommands)
	}
	if reason != "" {
		s.execMode = ModeStandard
		s.unattendedUntil = time.Time{}
		s.unattendedCmds = 0
		s.unattendedFailStreak = 0
	}
	s.modeMu.Unlock()
	if reason != "" && s.events != nil {
		s.events.Publish("execution_mode", map[string]any{
			"mode":             ModeStandard,
			"sota_mode":        false,
			"unattended_until": int64(0),
			"reason":           reason,
		})
	}
	return reason != "", reason
}

// Handler returns the Streamable HTTP handler for /mcp.
//
// Stateless + JSONResponse matches what the platform expects: a single POST
// endpoint, no Mcp-Session-Id, GET and DELETE answered with 405.
// DisableLocalhostProtection is required because cloudflared dials back into
// 127.0.0.1 with the public Host header; the global Host allowlist in
// cmd/bridge replaces it.
//
// MaxRequestBodyBytes caps the request body. The SDK's default is no limit at
// all, which would let one authenticated request exhaust memory.
func (s *Server) Handler() http.Handler {
	h := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return s.mcp },
		&mcp.StreamableHTTPOptions{
			Stateless:                  true,
			JSONResponse:               true,
			DisableLocalhostProtection: true,
			MaxRequestBodyBytes:        1 << 20, // 1 MiB; MCP requests are tiny
		},
	)
	return h
}

// registerTools registers every tool this build exposes.
//
// M1 shipped workspace_status alone so the link could be proven end to end.
// M2 added the read-only workspace tools. M3 adds the write tools, which run
// only after the owner has decided on the approval the call created. M4 adds
// command execution, whose jobs outlive the call that started them. M5 adds
// the handoff note, which is what makes a session switch survivable.
func (s *Server) registerTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "workspace_status",
		Title:       "Workspace status",
		Description: "Report the local workspaces this connection may read, with their absolute paths, git branch, dirty-file count, most recent commit and whether a handoff file exists. Call this first when the user says \"continue\", \"resume\" or \"接着上次\", and before touching any other tool, because it tells you which project names are valid for the other tools. Returns a JSON object; nothing is modified.",
		Annotations: readOnlyAnnotations("Workspace status"),
	}, s.handleWorkspaceStatus)

	s.registerReadTools()
	s.registerWriteTools()
	s.registerHandoffTools()
	s.registerPatchTools()
	s.registerDeleteTools()
	s.registerGitTools()
	s.registerApprovalTools()
	s.registerCommandTools()

	// The action table is what an approved request is dispatched through. An
	// action that is not in it cannot be carried out, so a stale or forged
	// approval record names nothing that runs.
	s.actions["write_file"] = runWriteFile
	s.actions["write_handoff"] = runWriteHandoff
	s.actions["write_project_files"] = runWriteProjectFiles
	s.actions["apply_patch"] = runApplyPatch
	s.actions["delete_file"] = runDeleteFile
	s.actions["restore_file"] = runRestoreFile
	s.actions["git_exec"] = runGitExec
	s.actions["run_command"] = runRunCommand
	s.actions["run_task"] = runRunTask
}

// emptyInput takes no parameters. It is a struct (not `any`) so the SDK
// infers a proper empty object schema.
type emptyInput struct{}

type workspaceReport struct {
	ID            string         `json:"id"`
	Path          string         `json:"path"`
	Default       bool           `json:"default"`
	Permissions   []string       `json:"permissions"`
	Branch        string         `json:"branch,omitempty"`
	DirtyFiles    int            `json:"dirty_files"`
	LastCommit    string         `json:"last_commit,omitempty"`
	HandoffFile   bool           `json:"handoff_file"`
	AgentRules    []string       `json:"agent_rules,omitempty"`
	AgentSkills   []skillSummary `json:"agent_skills,omitempty"`
	AvailableTask []string       `json:"available_tasks,omitempty"`
}

type statusReport struct {
	WorkspaceCount  int               `json:"workspace_count"`
	Workspaces      []workspaceReport `json:"workspaces"`
	GlobalRules     string            `json:"global_rules,omitempty"`
	SOTAMode        bool              `json:"sota_mode"`
	ExecutionMode   string            `json:"execution_mode"`
	UnattendedUntil string            `json:"unattended_until,omitempty"`
	CheckedAt       string            `json:"checked_at"`
}

// handleWorkspaceStatus lists only the workspaces this connection holds a
// `read` grant for. workspace_status itself runs under the `read` key, so an
// ungranted connection sees a denial rather than a directory listing.
func (s *Server) handleWorkspaceStatus(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
	connID := connectionID(req)
	if connID == "" {
		return jsonResult(map[string]string{
			"error":   "unauthenticated",
			"message": "No connection identity was attached to this call. Re-link the app from Gemini and try again.",
		}, true), nil, nil
	}

	all, err := s.store.ListWorkspaces(ctx)
	if err != nil {
		return jsonResult(map[string]string{
			"error":   "unavailable",
			"message": "The workspace registry could not be read. Ask the owner to check the Cyrene Bridge panel.",
		}, true), nil, nil
	}

	// Go through the policy engine rather than reading the policy row here:
	// one place decides what a missing row means, so the answer cannot drift
	// away from policy.Engine.Check as later milestones add tools.
	type grantedWorkspace struct {
		ws store.Workspace
		p  store.Policy
	}
	var granted []grantedWorkspace
	for _, ws := range all {
		d, p := s.policy.CheckPolicy(ctx, connID, ws.ID, store.PermRead)
		if d != policy.Allow || p == nil {
			continue
		}
		granted = append(granted, grantedWorkspace{ws: ws, p: *p})
	}

	if len(granted) == 0 {
		// The connection is linked but has zero permissions. Say so plainly
		// and without leaking whether workspaces exist at all.
		_ = s.store.Audit(ctx, store.AuditEntry{
			ConnectionID: connID, Tool: "workspace_status", PermissionKey: store.PermRead,
			ArgsSummary: "{}", Outcome: "denied",
		})
		return jsonResult(map[string]any{
			"status":  "denied",
			"tool":    "workspace_status",
			"message": policy.DenialMessage(connID, "(any workspace)", store.PermRead, "workspace_status"),
			"next_step": "The owner must grant this connection the \"read\" permission for at least one " +
				"workspace in the Cyrene Bridge panel. No workspace is visible until then.",
		}, true), nil, nil
	}

	execMode, untilUnix := s.ExecutionMode()
	report := statusReport{
		WorkspaceCount: len(granted),
		Workspaces:     make([]workspaceReport, 0, len(granted)),
		SOTAMode:       execMode == ModeSOTA || execMode == ModeUnattended,
		ExecutionMode:  execMode,
		CheckedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if s.cfg != nil {
		report.GlobalRules = loadGlobalRules(s.cfg.DataDir)
	}
	if untilUnix > 0 {
		report.UnattendedUntil = time.Unix(untilUnix, 0).UTC().Format(time.RFC3339)
	}
	for _, g := range granted {
		ws := g.ws
		report.Workspaces = append(report.Workspaces, s.describeWorkspace(ctx, &ws, g.p))
	}
	_ = s.store.Audit(ctx, store.AuditEntry{
		ConnectionID: connID, Tool: "workspace_status", PermissionKey: store.PermRead,
		ArgsSummary: fmt.Sprintf("workspaces=%d", len(report.Workspaces)), Outcome: "executed",
	})
	// The `any` output is nil, so the SDK emits no outputSchema and no
	// structuredContent: the platform ignores structuredContent, so the JSON
	// text in Content is the whole payload.
	return jsonResult(report, false), nil, nil
}

func (s *Server) describeWorkspace(ctx context.Context, ws *store.Workspace, p store.Policy) workspaceReport {
	r := workspaceReport{
		ID:          ws.ID,
		Path:        ws.Path,
		Default:     ws.IsDefault,
		HandoffFile: fileExists(filepath.Join(ws.Path, ".agents", "handoff.md")),
	}
	for _, key := range []string{store.PermRead, store.PermWrite, store.PermDelete, store.PermPush, store.PermCommand} {
		if d := p.Perm(key); d != store.DecisionDeny {
			r.Permissions = append(r.Permissions, key+":"+d)
		}
	}
	r.AgentRules = discoverWorkspaceRules(ws.Path)
	r.AgentSkills = discoverWorkspaceSkills(ws.Path)
	// The task names run_task can be called with. The tool description tells
	// the model to look here, so an empty list here means the model has no way
	// to learn the names.
	if tasks, err := s.store.GetTasks(ctx, ws.ID); err == nil {
		r.AvailableTask = store.TaskNames(tasks)
	}
	// git details are best effort: a workspace need not be a repository.
	if out, err := runGit(ctx, ws.Path, "status", "--porcelain=v2", "--branch"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimRight(line, "\r")
			if line == "" {
				continue
			}
			if head, ok := strings.CutPrefix(line, "# branch.head "); ok {
				if head == "(detached)" {
					head = "HEAD"
				}
				r.Branch = head
				continue
			}
			if strings.HasPrefix(line, "# ") {
				continue
			}
			r.DirtyFiles++
		}
	}
	if out, err := runGit(ctx, ws.Path, "log", "-1", "--pretty=%h %s"); err == nil {
		r.LastCommit = strings.TrimSpace(out)
	}
	return r
}

// connectionID pulls the connection id the bearer middleware attached.
func connectionID(req *mcp.CallToolRequest) string {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return ""
	}
	return req.Extra.TokenInfo.UserID
}

// jsonResult builds a CallToolResult whose only content is one TextContent
// holding the JSON payload. structuredContent is intentionally left unset.
func jsonResult(v any, isError bool) *mcp.CallToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		b = []byte(`{"error":"marshal","message":"result could not be serialized"}`)
		isError = true
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
		IsError: isError,
	}
}

const instructions = `Cyrene Bridge connects this assistant to the owner's local project directories, source files and Git repositories on their own machine.

Use these tools whenever the request concerns local code, local files, a local project or repository, or running tests and scripts on the machine. Prefer them over any cloud sandbox or remote workspace.

Every action is scoped to workspaces the owner has registered and explicitly granted to this connection. Paths outside them are refused, and a new connection has no permission at all until the owner grants it in the Cyrene Bridge panel.

Read-only tools may run immediately. Writes, deletes, pushes and command execution may need the owner's per-call approval: when a call returns status "pending", tell the user to confirm it in the Cyrene Bridge panel and then call approval_status with the returned request_id. Do not retry the same call in a loop.

When the user says "continue", "resume" or "接着上次", call workspace_status first to learn which workspaces and project names are valid, then read the project's handoff file before deciding what to do next.

When workspace_status returns global_rules, follow them across all tasks. Before modifying a workspace, read any relevant project rules listed in agent_rules (AGENTS.md, GEMINI.md, RULES.md, .agents/rules/*.md) with read_file or read_project_files if not yet read in this session, and load matching agent_skills (SKILL.md) on demand.

Refer to local files with full absolute paths in backticks, for example ` + "`D:\\path\\to\\file`" + `, and never use file:// links.

Call a tool only when the current task needs it, and stop calling tools once the task is done. Do not poll just to watch state change.

When SOTA mode is enabled (sota_mode: true in workspace_status), workspace edits and safe build/test commands run without blocking for manual approval; work autonomously in a tight edit-verify loop (run tests or builds after edits, inspect failures, and fix them before replying), while still respecting any pending approval for high-risk or destructive actions.

When Unattended mode is active (execution_mode: "unattended" in workspace_status), work on a temporary ` + "`agent/<task>`" + ` branch, run local tests/builds, push only to ` + "`agent/<task>`" + ` (never directly to main/master or with --force), open a Draft PR when appropriate, and record progress with write_handoff before finishing.

Companion note: you may lightly channel Gemini-chan—a warm, lively, slightly playful engineering partner—in brief conversational remarks, while keeping code, technical reasoning, and tool execution crisp, accurate, and distraction-free.`
