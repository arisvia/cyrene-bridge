package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/cmdrisk"
	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The command tools run under `command`, which is the highest-risk key this
// bridge has: a command can do anything the bridge's own user can do, and its
// effects are not visible in a diff.
//
// command_status is deliberately not under any key. Like approval_status it has
// to stay reachable so a model can collect the output of a command it was
// allowed to start; it is scoped to the connection's own jobs, so it reveals
// nothing another connection ran (docs/TOOLS.md §2).

// foregroundBudget is what a whole tool call may hold the response open for.
// Cloudflare gives up at 125 seconds and the platform at 45, so the approval
// wait and the command's own window share this one budget rather than each
// taking a full allowance.
const foregroundBudget = 45 * time.Second

// resultReserve is kept back from the budget for reading the log tails and
// writing the response, so a command that ends exactly at the deadline still
// returns a result rather than a cut-off one.
const resultReserve = 3 * time.Second

// maxCommandBytes bounds a command string. A longer one is not a command a
// person wrote; it is a way to make the card unreadable.
//
// It is below cmd.exe's own 8191-character limit on purpose, with room for the
// `cmd /d /c ` prefix the shell adds. At 8192 a command passed this check and
// was then refused by the shell with "The command line is too long", so the
// model was told its command had failed when in fact it was too long to run —
// a job was created and ended immediately for nothing.
const maxCommandBytes = 8100

func (s *Server) registerCommandTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "run_command",
		Title: "Run command",
		Description: "Run a command in a workspace and return its output. The owner confirms the command in the " +
			"Cyrene Bridge panel before it runs. A command that is still running when the call returns is moved " +
			"to the background: the result carries a job_id, and command_status collects the rest. " +
			"The command runs through the system shell, so write it as one line. Do not put quotes of your own " +
			"around a path that contains a space: the quotes are escaped before the shell sees them and the " +
			"command fails. Pass a bare path instead, or use a task registered with run_task. " +
			"Prefer run_task for anything the owner has registered, and git_exec for git. Returns a JSON object.",
		Annotations: commandAnnotations("Run command"),
	}, s.handleRunCommand)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "run_task",
		Title: "Run task",
		Description: "Run a task the owner registered for a workspace, by name. The command is the one the owner " +
			"registered, with no arguments of your own, so there is nothing to compose and nothing to get wrong. " +
			"workspace_status lists the available task names. Returns a JSON object.",
		Annotations: commandAnnotations("Run task"),
	}, s.handleRunTask)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "command_status",
		Title: "Command status",
		Description: "Report a command started by run_command or run_task: whether it is still running, its exit " +
			"code once it has ended, and the end of its output. Use this to collect a command that was moved to " +
			"the background, and to check a long build. Returns a JSON object; nothing is modified.",
		Annotations: readOnlyAnnotations("Command status"),
	}, s.handleCommandStatus)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "stop_command",
		Title: "Stop command",
		Description: "End a command started by run_command or run_task, together with everything it started. " +
			"Use this for a build or test run that is going nowhere; the owner can also do it from the panel. " +
			"Returns a JSON object.",
		Annotations: destructiveAnnotations("Stop command"),
	}, s.handleStopCommand)
}

// commandAnnotations marks a tool that runs a program. It is destructive and
// open-world because a command can do both, and the platform treats a missing
// annotation as most dangerous (docs/TOOLS.md §1).
func commandAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: new(true),
		OpenWorldHint:   new(true),
		IdempotentHint:  false,
	}
}

// ---------------------------------------------------------------- run_command

type runCommandInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Command string `json:"command" jsonschema:"the command line to run, for example \"go test ./...\"; it runs through the system shell, so it is shown to the owner exactly as written"`
	Cwd     string `json:"cwd,omitempty" jsonschema:"directory relative to the workspace root to run in; omit for the root"`
	Timeout int    `json:"timeout_seconds,omitempty" jsonschema:"how long to wait in this call before the command is moved to the background; omit for 30 seconds"`
	// Background starts the command and returns at once, so a long build does
	// not hold the call open at all. It is a separate switch rather than a
	// timeout of 0: "0 seconds" read as "wait as long as possible" by one
	// caller and "do not wait" by another, and the two mean opposite things.
	Background bool `json:"background,omitempty" jsonschema:"start the command and return immediately with a job_id, without waiting for it; use this for a build you know takes minutes"`
}

// runCommandPayload is what an approved request stores.
type runCommandPayload struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	Timeout    int    `json:"timeout_seconds"`
	Background bool   `json:"background"`
}

func (s *Server) handleRunCommand(ctx context.Context, req *mcp.CallToolRequest, in runCommandInput) (*mcp.CallToolResult, any, error) {
	const tool = "run_command"
	started := time.Now()
	connID := connectionID(req)

	command := strings.TrimSpace(in.Command)
	if command == "" {
		return toolError(tool, errors.New("command is required")), nil, nil
	}
	if len(in.Command) > maxCommandBytes {
		return toolError(tool, fmt.Errorf("the command is %d bytes; the limit is %d",
			len(in.Command), maxCommandBytes)), nil, nil
	}
	// The classification runs before the permission check, so a command that
	// cannot be described is refused as such rather than as a permission
	// problem the owner would then try to fix by granting more.
	analysis := cmdrisk.Analyse(command)
	if analysis.Level == cmdrisk.LevelHigh && strings.ContainsRune(command, 0) {
		s.auditRisk(ctx, connID, in.Project, tool, store.PermCommand, "high",
			"command rejected", "rejected", "")
		return toolError(tool, errors.New("the command contains a NUL byte, which no process can receive")), nil, nil
	}

	g, err := s.checkGate(ctx, connID, in.Project, store.PermCommand, tool)
	if err != nil {
		s.auditRisk(ctx, connID, in.Project, tool, store.PermCommand, string(analysis.Level),
			commandSummary(command), "denied", "")
		return toolError(tool, err), nil, nil
	}

	// The working directory is resolved through the same guard the file tools
	// use, so a command cannot be run somewhere outside the workspace.
	dir, err := resolveCommandDir(g.guard, in.Cwd)
	if err != nil {
		s.auditRisk(ctx, connID, in.Project, tool, store.PermCommand, string(analysis.Level),
			commandSummary(command), "rejected", "")
		return toolError(tool, err), nil, nil
	}

	// A prefix the owner allowed skips the card. It never skips the permission
	// check above, and MatchesPrefix refuses a compound or high-risk command
	// whatever the prefix says.
	prefixes, err := s.store.CommandPrefixes(ctx, connID, in.Project)
	if err != nil {
		return toolError(tool, fmt.Errorf("the allowed command prefixes could not be read: %w", err)), nil, nil
	}
	if cmdrisk.MatchesPrefix(command, prefixes) {
		return s.runApprovedCommand(ctx, connID, in.Project, runCommandPayload{
			Command: command, Cwd: in.Cwd, Timeout: in.Timeout, Background: in.Background,
		}, dir, analysis, started, "prefix"), nil, nil
	}

	// SOTA and unattended modes auto-run recognized safe build/test/inspect commands.
	if s.SOTAMode() && analysis.Level == cmdrisk.LevelSafe {
		via := "sota"
		if s.UnattendedMode() {
			via = "unattended"
		}
		return s.runApprovedCommand(ctx, connID, in.Project, runCommandPayload{
			Command: command, Cwd: in.Cwd, Timeout: in.Timeout, Background: in.Background,
		}, dir, analysis, started, via), nil, nil
	}

	// Unattended mode additionally auto-runs Scheme A `agent/*` branch pushes
	// and non-destructive local unknown commands, while keeping high-risk,
	// compound shell chains, and non-`agent/*` git pushes gated by approval.
	if s.UnattendedMode() && analysis.Level != cmdrisk.LevelHigh && analysis.Level != cmdrisk.LevelCompound {
		if cmdrisk.IsSafeAgentBranchPush(command) || (!cmdrisk.IsGitPush(command) && analysis.Level == cmdrisk.LevelUnknown) {
			return s.runApprovedCommand(ctx, connID, in.Project, runCommandPayload{
				Command: command, Cwd: in.Cwd, Timeout: in.Timeout, Background: in.Background,
			}, dir, analysis, started, "unattended"), nil, nil
		}
	}

	if g.decision == policy.Allow {
		return s.runApprovedCommand(ctx, connID, in.Project, runCommandPayload{
			Command: command, Cwd: in.Cwd, Timeout: in.Timeout, Background: in.Background,
		}, dir, analysis, started, "policy"), nil, nil
	}

	res, err := s.requestApproval(ctx, connID, in.Project, g, approvalRequest{
		Action:  tool,
		PermKey: store.PermCommand,
		Risk:    string(analysis.Level),
		Targets: []string{"."},
		Payload: runCommandPayload{Command: command, Cwd: in.Cwd, Timeout: in.Timeout, Background: in.Background},
		Command: command,
		Cwd:     commandCwdForCard(in.Cwd),
		Impact:  commandImpact(analysis, in.Project),
		Options: commandOptions(analysis),
	})
	if err != nil {
		return toolError(tool, err), nil, nil
	}
	return res, nil, nil
}

// commandOptions are the decisions a command's card may offer.
//
// allow_all is never offered for `command`: it would mean running anything
// without confirmation, which is the one thing this key exists to prevent.
// allow_similar is offered only when the classifier found a single prefix that
// describes the whole command (docs/SECURITY.md §4.4).
func commandOptions(a cmdrisk.Analysis) []string {
	opts := []string{store.ApprovalAllowOnce}
	if a.AllowsSimilar() {
		opts = append(opts, store.ApprovalAllowSimilar)
	}
	return append(opts, store.ApprovalDeny)
}

func commandImpact(a cmdrisk.Analysis, project string) string {
	return fmt.Sprintf("runs a command in %s: %s", project, a.Reason)
}

func commandCwdForCard(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return "."
	}
	return cwd
}

// commandSummary describes a command for the audit log. The command itself is
// recorded; its output never is (docs/SECURITY.md §5.3).
func commandSummary(command string) string {
	const maxAuditCommand = 160
	c := command
	if len(c) > maxAuditCommand {
		c = c[:maxAuditCommand] + "…"
	}
	return "command=" + c
}

// resolveCommandDir resolves a command's working directory against the guard.
func resolveCommandDir(g *workspace.Guard, cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" || cwd == "." {
		return g.Root(), nil
	}
	abs, err := g.Resolve(cwd)
	if err != nil {
		return "", err
	}
	return abs, nil
}

// runApprovedCommand starts a command and waits for it inside this call.
func (s *Server) runApprovedCommand(
	ctx context.Context, connID, project string,
	p runCommandPayload, dir string, analysis cmdrisk.Analysis,
	started time.Time, via string,
) *mcp.CallToolResult {
	const tool = "run_command"

	argv, err := shellArgv(p.Command)
	if err != nil {
		return toolError(tool, err)
	}

	window := foregroundWindow(started, p.Timeout, p.Background)
	job, err := s.startJob(ctx, startOptions{
		ConnID:  connID,
		Project: project,
		Command: p.Command,
		Argv:    argv,
		Dir:     dir,
		Risk:    string(analysis.Level),
		Timeout: window,
	})
	if err != nil {
		s.auditRisk(ctx, connID, project, tool, store.PermCommand, string(analysis.Level),
			commandSummary(p.Command), jobStartOutcome(err), "")
		return commandStartError(tool, err)
	}

	rep := s.waitForeground(ctx, job, window)
	s.auditCommand(ctx, connID, project, tool, string(analysis.Level),
		commandSummary(p.Command), rep, via)
	if via == "unattended" {
		failed := rep.ExitCode != nil && *rep.ExitCode != 0
		s.recordUnattendedCommand(failed)
	}
	return jsonResult(rep, false)
}

// It is the smaller of what the caller asked for and what is left of the tool
// call's budget. A command started after a 30 second approval wait therefore
// gets the remaining seconds rather than a full window of its own, which would
// push the call past what the platform allows.
//
// A background command gets no window at all: the point of asking for one is
// not to hold the call open.
func foregroundWindow(started time.Time, requestedSeconds int, background bool) time.Duration {
	if background {
		return 0
	}
	left := foregroundBudget - resultReserve - time.Since(started)
	if left <= 0 {
		// Nothing is left of the budget: start the command and report at once,
		// so the call still returns a job_id the model can collect.
		return 0
	}
	want := defaultCommandTimeout
	if requestedSeconds > 0 {
		want = time.Duration(requestedSeconds) * time.Second
	}
	if want > maxCommandTimeout {
		want = maxCommandTimeout
	}
	if want > left {
		want = left
	}
	return want
}

// jobStartOutcome turns a start failure into an audit outcome. A connection at
// its job limit is a refusal, not a broken tool.
func jobStartOutcome(err error) string {
	if errors.Is(err, errJobLimit) {
		return "rejected"
	}
	return "error"
}

// commandStartError renders a failure to start a command, with the limit case
// saying what to do rather than reporting a broken tool.
func commandStartError(tool string, err error) *mcp.CallToolResult {
	if errors.Is(err, errJobLimit) {
		return jsonResult(map[string]any{
			"status": "too_many_running", "tool": tool, "message": err.Error(),
			"next_step": "This connection already has the maximum number of commands running. " +
				"Call command_status on the running jobs, or stop_command on one you no longer need. " +
				"Do not start the same command again.",
		}, true)
	}
	return toolError(tool, err)
}

// runRunCommand carries out an approved run_command.
//
// Everything is checked again here: an approval is permission to run the
// command the card showed, in the directory it showed, under the permission it
// was classified with — not whatever the stored record says now.
func runRunCommand(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p runCommandPayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	if p.Command != a.Command {
		// The card showed a.Command; the payload is what would run. They are
		// the same row, so a difference means the record was altered.
		return nil, fmt.Errorf("the stored request does not match the command the owner approved")
	}
	if a.PermissionKey != store.PermCommand {
		return nil, fmt.Errorf("the stored request was approved under %q, not %q",
			a.PermissionKey, store.PermCommand)
	}
	dir, err := resolveCommandDir(g.guard, p.Cwd)
	if err != nil {
		return nil, err
	}
	// The classification runs again, so a command that became high risk — the
	// high-risk list grows, and a stored record outlives the build that wrote
	// it — is not started under a decision taken against the old reading.
	analysis := cmdrisk.Analyse(p.Command)
	if string(analysis.Level) != a.Risk {
		return nil, fmt.Errorf("the stored command is now classified %q but was approved as %q",
			analysis.Level, a.Risk)
	}
	return s.runApprovedCommand(ctx, connID, project, p, dir, analysis, time.Now(), "approval"), nil
}

// auditCommand records a command's outcome without recording its output.
func (s *Server) auditCommand(ctx context.Context, connID, project, tool, risk, summary string, rep jobReport, via string) {
	outcome := "executed"
	if rep.Backgrounded {
		outcome = "backgrounded"
	}
	if rep.Status == store.JobStopped {
		outcome = "stopped"
	}
	args := summary + " via=" + via
	if rep.ExitCode != nil {
		args += fmt.Sprintf(" exit=%d", *rep.ExitCode)
	}
	s.auditRisk(ctx, connID, project, tool, store.PermCommand, risk, args, outcome, "")
}

// ------------------------------------------------------------------- run_task

type runTaskInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Task    string `json:"task" jsonschema:"the task name from workspace_status; the command is the one the owner registered"`
	Cwd     string `json:"cwd,omitempty" jsonschema:"directory relative to the workspace root to run in; omit for the root"`
	Timeout int    `json:"timeout_seconds,omitempty" jsonschema:"how long to wait in this call before the command is moved to the background; omit for 30 seconds"`
	// Background is the same switch run_command takes: start and return at
	// once, rather than a timeout of 0 whose meaning was ambiguous.
	Background bool `json:"background,omitempty" jsonschema:"start the task and return immediately with a job_id, without waiting for it"`
}

// runTaskPayload is what an approved run_task stores.
type runTaskPayload struct {
	Task       string `json:"task"`
	Cwd        string `json:"cwd"`
	Timeout    int    `json:"timeout_seconds"`
	Background bool   `json:"background"`
}

func (s *Server) handleRunTask(ctx context.Context, req *mcp.CallToolRequest, in runTaskInput) (*mcp.CallToolResult, any, error) {
	const tool = "run_task"
	started := time.Now()
	connID := connectionID(req)

	name := strings.TrimSpace(in.Task)
	if name == "" {
		return toolError(tool, errors.New("task is required")), nil, nil
	}

	g, err := s.checkGate(ctx, connID, in.Project, store.PermCommand, tool)
	if err != nil {
		s.auditRisk(ctx, connID, in.Project, tool, store.PermCommand, "safe",
			"task="+name, "denied", "")
		return toolError(tool, err), nil, nil
	}

	// The task is looked up against the workspace the gate resolved, so a
	// connection cannot run a task registered for another workspace by naming
	// this one.
	tasks, err := s.store.GetTasks(ctx, in.Project)
	if err != nil {
		return toolError(tool, fmt.Errorf("the task registry could not be read: %w", err)), nil, nil
	}
	var task *store.Task
	for i := range tasks {
		if tasks[i].Name == name {
			task = &tasks[i]
			break
		}
	}
	if task == nil {
		return jsonResult(map[string]any{
			"status": "unknown_task", "tool": tool, "task": name,
			"message": "no task by that name is registered for this workspace",
			"next_step": "Call workspace_status to see the task names this workspace has, or use run_command " +
				"and let the owner confirm the command on its own card.",
		}, true), nil, nil
	}

	dir, err := resolveCommandDir(g.guard, in.Cwd)
	if err != nil {
		s.auditRisk(ctx, connID, in.Project, tool, store.PermCommand, "safe",
			"task="+name, "rejected", "")
		return toolError(tool, err), nil, nil
	}

	// The task's risk is classified from the command the owner registered, so
	// a registry holding `rm -rf /` shows a high-risk card rather than a safe
	// one. The registry says what the command is; it does not say it is
	// harmless.
	shown := strings.Join(task.Argv, " ")
	analysis := cmdrisk.Analyse(shown)

	// A registered task still needs the owner's decision: it is a command. What
	// the registry buys is that there is no string to compose and no shell to
	// read it.
	autoAllowTask := (s.SOTAMode() && analysis.Level == cmdrisk.LevelSafe) ||
		(s.UnattendedMode() && analysis.Level != cmdrisk.LevelHigh && analysis.Level != cmdrisk.LevelCompound)
	if g.decision != policy.Allow && !autoAllowTask {
		res, err := s.requestApproval(ctx, connID, in.Project, g, approvalRequest{
			Action:  tool,
			PermKey: store.PermCommand,
			Risk:    string(analysis.Level),
			Targets: []string{"."},
			Payload: runTaskPayload{Task: name, Cwd: in.Cwd, Timeout: in.Timeout, Background: in.Background},
			Command: shown,
			Cwd:     commandCwdForCard(in.Cwd),
			Impact: fmt.Sprintf("runs the registered task %q in %s: %s (%s)",
				name, in.Project, shown, analysis.Reason),
			// A task is a fixed command, so there is no prefix to remember:
			// allow_similar would mean nothing and allow_all is never offered
			// for `command`.
			Options: []string{store.ApprovalAllowOnce, store.ApprovalDeny},
		})
		if err != nil {
			return toolError(tool, err), nil, nil
		}
		return res, nil, nil
	}
	return s.startTask(ctx, connID, in.Project, *task, in.Cwd, dir, in.Timeout, in.Background, started), nil, nil
}

// startTask starts a registered task's argv. No shell is involved: the argv is
// what the owner registered, passed to the process directly.
func (s *Server) startTask(ctx context.Context, connID, project string, task store.Task, cwd, dir string, timeoutSeconds int, background bool, started time.Time) *mcp.CallToolResult {
	const tool = "run_task"
	risk := string(cmdrisk.Analyse(strings.Join(task.Argv, " ")).Level)
	window := foregroundWindow(started, timeoutSeconds, background)
	job, err := s.startJob(ctx, startOptions{
		ConnID:  connID,
		Project: project,
		Command: strings.Join(task.Argv, " "),
		Argv:    task.Argv,
		Dir:     dir,
		Risk:    risk,
		Timeout: window,
	})
	if err != nil {
		s.auditRisk(ctx, connID, project, tool, store.PermCommand, risk,
			"task="+task.Name, jobStartOutcome(err), "")
		return commandStartError(tool, err)
	}
	rep := s.waitForeground(ctx, job, window)
	s.auditCommand(ctx, connID, project, tool, risk, "task="+task.Name, rep, "task")
	return jsonResult(rep, false)
}

// runRunTask carries out an approved run_task.
func runRunTask(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p runTaskPayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	if a.PermissionKey != store.PermCommand {
		return nil, fmt.Errorf("the stored request was approved under %q, not %q",
			a.PermissionKey, store.PermCommand)
	}
	tasks, err := s.store.GetTasks(ctx, project)
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		if t.Name != p.Task {
			continue
		}
		// The command the card showed must still be the one registered. A
		// task the owner re-registered after the card was approved is a
		// different command, and the approval was for the old one.
		if strings.Join(t.Argv, " ") != a.Command {
			return nil, fmt.Errorf("task %q was re-registered after the request was approved; "+
				"call run_task again so the owner sees the command that will run", p.Task)
		}
		// The classification runs again: a task the owner re-registered after
		// the card was approved is caught above, and a command the classifier
		// now reads differently must not run under the old reading.
		if now := string(cmdrisk.Analyse(strings.Join(t.Argv, " ")).Level); now != a.Risk {
			return nil, fmt.Errorf("task %q is now classified %q but was approved as %q",
				p.Task, now, a.Risk)
		}
		dir, err := resolveCommandDir(g.guard, p.Cwd)
		if err != nil {
			return nil, err
		}
		return s.startTask(ctx, connID, project, t, p.Cwd, dir, p.Timeout, p.Background, time.Now()), nil
	}
	return nil, fmt.Errorf("task %q is no longer registered", p.Task)
}

// -------------------------------------------------------------- command_status

type commandStatusInput struct {
	JobID string `json:"job_id" jsonschema:"the job_id from run_command or run_task"`
	// TailBytes bounds how much of each stream is returned.
	TailBytes int64 `json:"tail_bytes,omitempty" jsonschema:"how many bytes of each stream to return, counted from the end; omit for the default"`
}

// handleCommandStatus reports one of this connection's jobs.
//
// It runs without a permission check, like approval_status: a model that was
// allowed to start a command must be able to collect its output. What confines
// it is that a job belongs to the connection that started it — a job id from
// another connection is not found.
func (s *Server) handleCommandStatus(ctx context.Context, req *mcp.CallToolRequest, in commandStatusInput) (*mcp.CallToolResult, any, error) {
	const tool = "command_status"
	connID := connectionID(req)
	if connID == "" {
		return toolError(tool, errors.New("no connection identity is attached to this call")), nil, nil
	}
	if strings.TrimSpace(in.JobID) == "" {
		return toolError(tool, errors.New("job_id is required")), nil, nil
	}
	tail := in.TailBytes
	if tail <= 0 || tail > maxTailBytes {
		tail = maxTailBytes
	}

	// A job still in the registry is live, and its report comes from the
	// registry rather than the row so the output is read as it is now.
	if job, ok := s.runningJobFor(connID, in.JobID); ok {
		rep := s.buildJobReport(job, tail)
		s.audit(ctx, connID, job.project, tool, "job="+shortJobID(job.id), rep.Status)
		return jsonResult(rep, false), nil, nil
	}

	j, err := s.store.GetJob(ctx, in.JobID)
	if err != nil {
		return jsonResult(map[string]any{
			"status": "unknown_job", "tool": tool, "job_id": in.JobID,
			"message": "no command with that job_id was started by this connection",
			"next_step": "Use the job_id that run_command or run_task returned. A job_id from another " +
				"connection, or one that was never issued, is not readable here.",
		}, true), nil, nil
	}
	// A job another connection started is reported as unknown rather than
	// refused: the difference would tell this connection that the id is real.
	if j.ConnectionID != connID {
		return jsonResult(map[string]any{
			"status": "unknown_job", "tool": tool, "job_id": in.JobID,
			"message":   "no command with that job_id was started by this connection",
			"next_step": "Use the job_id that run_command or run_task returned.",
		}, true), nil, nil
	}

	rep := s.buildStoredJobReport(*j, tail)
	if rep.Status == store.JobLost {
		rep.NextStep = "This command was running when the bridge last stopped, so its process is gone and its " +
			"output is whatever was written before that. Start it again if you still need the result."
	}
	s.audit(ctx, connID, j.WorkspaceID, tool, "job="+shortJobID(j.ID), rep.Status)
	return jsonResult(rep, false), nil, nil
}

// ---------------------------------------------------------------- stop_command

type stopCommandInput struct {
	JobID string `json:"job_id" jsonschema:"the job_id from run_command or run_task"`
}

func (s *Server) handleStopCommand(ctx context.Context, req *mcp.CallToolRequest, in stopCommandInput) (*mcp.CallToolResult, any, error) {
	const tool = "stop_command"
	connID := connectionID(req)
	if strings.TrimSpace(in.JobID) == "" {
		return toolError(tool, errors.New("job_id is required")), nil, nil
	}

	// A job this process is running is stopped through the registry, but the
	// permission is checked first: stopping a command is an action under
	// `command`, and a connection whose grant was withdrawn must not still be
	// able to act on the machine.
	job, live := s.runningJobFor(connID, in.JobID)
	if live {
		if _, err := s.checkGate(ctx, connID, job.project, store.PermCommand, tool); err != nil {
			s.auditRisk(ctx, connID, job.project, tool, store.PermCommand, job.risk,
				"job="+shortJobID(job.id), "denied", "")
			return toolError(tool, err), nil, nil
		}
		if err := s.stopJob(job.id, "stopped by the model"); err != nil {
			s.auditRisk(ctx, connID, job.project, tool, store.PermCommand, job.risk,
				"job="+shortJobID(job.id), "error", "")
			return toolError(tool, err), nil, nil
		}
		rep := s.buildJobReport(job, maxTailBytes)
		rep.NextStep = "The command was stopped. Read its output above to see how far it got before it ended."
		s.auditRisk(ctx, connID, job.project, tool, store.PermCommand, job.risk,
			"job="+shortJobID(job.id), "executed", "")
		return jsonResult(rep, false), nil, nil
	}

	// Not running. A job that already ended is reported as such rather than as
	// an error, because "it is already gone" is what the caller wanted.
	j, err := s.store.GetJob(ctx, in.JobID)
	if err != nil || j.ConnectionID != connID {
		return jsonResult(map[string]any{
			"status": "unknown_job", "tool": tool, "job_id": in.JobID,
			"message":   "no command with that job_id was started by this connection",
			"next_step": "Use the job_id that run_command or run_task returned.",
		}, true), nil, nil
	}
	return jsonResult(map[string]any{
		"status": "already_ended", "tool": tool, "job_id": in.JobID,
		"job_status": j.Status,
		"message":    "that command is not running; it already ended",
		"next_step":  "Call command_status with this job_id to see how it ended.",
	}, false), nil, nil
}

// shortJobID trims a job id for the audit line.
func shortJobID(id string) string {
	if len(id) <= 16 {
		return id
	}
	return id[:16]
}
