package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ApprovalTTL is how long a request waits for the owner. It is deliberately
// longer than the same-turn window: a request that times out inside the turn
// stays available through approval_status, so the model can collect the answer
// after the user has had time to look at the diff.
const ApprovalTTL = 5 * time.Minute

// maxPendingApprovals bounds the requests one connection may have waiting.
// Without it a connection could create requests faster than anyone could
// answer them, and the panel would be unusable. The bound is per connection
// rather than global, so one connection cannot starve every other one's
// approvals.
const maxPendingApprovals = 32

// Publisher is the panel's event channel, as far as the tool layer needs it.
// Declaring it here keeps mcpserver from importing the panel package.
type Publisher interface {
	Publish(eventType string, payload any)
}

// Notifier tells the owner, outside the panel, that a decision is waiting.
// Declaring it here keeps mcpserver from importing the notify package's
// desktop dependency, the same way Publisher keeps it from the panel.
//
// It takes no arguments: the text is built by the implementation, so nothing
// from a request — a command, a path, a diff — can reach a lock screen.
type Notifier interface {
	ApprovalPending()
}

// pendingApproval is what a tool gets back when the call needs the owner.
type pendingApproval struct {
	RequestID string   `json:"request_id"`
	Status    string   `json:"status"`
	Action    string   `json:"action"`
	Targets   []string `json:"targets"`
	Impact    string   `json:"impact,omitempty"`
	ExpiresAt string   `json:"expires_at"`
	NextStep  string   `json:"next_step"`
	// Diff is included when the owner is being asked about a write, so the
	// model can show the user what is waiting rather than only saying that
	// something is.
	Diff string `json:"diff,omitempty"`
}

// approvalRequest describes a call that needs the owner to confirm it.
type approvalRequest struct {
	Action  string
	PermKey string
	Risk    string
	Targets []string
	Payload any
	Diff    string
	Impact  string
	Command string
	Cwd     string
	// Options are the decisions the panel may offer. A destructive action
	// never offers allow_all, and a compound command never offers
	// allow_similar (docs/SECURITY.md §4.4).
	Options []string
}

// gate is the outcome of the permission check for a tool call.
type gate struct {
	// decision is what the policy said.
	decision policy.Decision
	guard    *workspace.Guard
	ws       store.Workspace
	// revision is the policy revision the decision was read under, so a later
	// approval can be invalidated if the grant changed meanwhile.
	revision int64
}

// checkGate is the single gate every tool passes through. It checks the policy
// for one permission key and resolves the workspace.
//
// The read tools call it with PermRead; the write tools with PermWrite, the
// delete tools with PermDelete. A handler that skips it would be a way around
// the permission model, so none does.
func (s *Server) checkGate(ctx context.Context, connID, project, permKey, tool string) (*gate, error) {
	if connID == "" {
		return nil, errors.New("no connection identity is attached to this call")
	}
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, errors.New("project is required; call workspace_status to see the valid names")
	}

	// The policy check comes first, and against the workspace row rather than
	// the path: a connection must not learn that a workspace exists by
	// guessing its name.
	decision := s.policy.Check(ctx, connID, project, permKey)
	if decision == policy.Deny {
		return nil, errDenied{policy.DenialMessage(connID, project, permKey, tool)}
	}
	p, err := s.store.GetPolicy(ctx, connID, project)
	if err != nil {
		// The engine already answered deny for a missing row, so a failure here
		// is a real database problem.
		return nil, errDenied{policy.DenialMessage(connID, project, permKey, tool)}
	}
	ws, err := s.store.GetWorkspace(ctx, project)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, errDenied{policy.DenialMessage(connID, project, permKey, tool)}
		}
		return nil, fmt.Errorf("the workspace registry could not be read: %w", err)
	}
	g, err := workspace.New(ws.Path, s.cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("workspace %q is not usable: %w", project, err)
	}
	return &gate{decision: decision, guard: g, ws: *ws, revision: p.Revision}, nil
}

// resolveWorkspace is the read-tool form of checkGate.
func (s *Server) resolveWorkspace(ctx context.Context, connID, project, tool string) (*workspace.Guard, store.Workspace, error) {
	g, err := s.checkGate(ctx, connID, project, store.PermRead, tool)
	if err != nil {
		return nil, store.Workspace{}, err
	}
	if g.decision != policy.Allow {
		// An ask decision on read is treated as deny until M3 wires the
		// approval flow into the read tools too; M2 only opened `read`.
		return nil, store.Workspace{}, errDenied{policy.DenialMessage(connID, project, store.PermRead, tool)}
	}
	return g.guard, g.ws, nil
}

// requestApproval runs a call that needs the owner's confirmation.
//
// It creates the record, notifies the panel and waits up to the configured
// window. A decision inside the window returns the tool's own result in the
// same turn; otherwise the model gets a pending request it can collect later
// through approval_status. Nothing is executed until the owner has decided.
func (s *Server) requestApproval(ctx context.Context, connID, project string, g *gate, req approvalRequest) (*mcp.CallToolResult, error) {
	pending, err := s.store.CountPendingForConnection(ctx, connID)
	if err != nil {
		return nil, fmt.Errorf("the approval queue could not be read: %w", err)
	}
	if pending >= maxPendingApprovals {
		return jsonResult(map[string]any{
			"status":  "queue_full",
			"tool":    req.Action,
			"message": fmt.Sprintf("this connection already has %d requests waiting for the owner", pending),
			"next_step": "Tell the user this connection has too many requests waiting and that they can " +
				"clear them in the Cyrene Bridge panel. Do not retry until they say so.",
		}, true), nil
	}

	payload, err := json.Marshal(req.Payload)
	if err != nil {
		return nil, fmt.Errorf("the request could not be encoded: %w", err)
	}
	id, err := util.RandomHex(16)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	a := store.Approval{
		ID:             "apr_" + id,
		ConnectionID:   connID,
		WorkspaceID:    project,
		Action:         req.Action,
		PermissionKey:  req.PermKey,
		Risk:           req.Risk,
		Targets:        req.Targets,
		Payload:        string(payload),
		Diff:           req.Diff,
		Impact:         req.Impact,
		Command:        req.Command,
		Cwd:            req.Cwd,
		AllowOptions:   req.Options,
		PolicyRevision: g.revision,
		CreatedAt:      now.Unix(),
		ExpiresAt:      now.Add(ApprovalTTL).Unix(),
	}
	if err := s.store.InsertApproval(ctx, a); err != nil {
		return nil, fmt.Errorf("the approval request could not be stored: %w", err)
	}
	if s.events != nil {
		s.events.Publish("approval", map[string]any{
			"id": a.ID, "action": a.Action, "connection_id": connID, "workspace_id": project,
			"risk": a.Risk, "impact": a.Impact, "targets": a.Targets,
		})
	}
	// The panel's SSE only reaches a tab that is open. A request created while
	// the browser is in the background would otherwise wait out its TTL with
	// nobody looking, and the model would be left waiting for an answer that
	// was never going to come.
	if s.notifier != nil {
		s.notifier.ApprovalPending()
	}
	s.auditRisk(ctx, connID, project, req.Action, req.PermKey, req.Risk,
		fmt.Sprintf("targets=%d", len(req.Targets)), "pending", a.ID)

	// Wait for the owner inside this turn.
	if s.cfg.ApprovalWait > 0 {
		decided, err := s.waitForDecision(ctx, a.ID, s.cfg.ApprovalWait)
		if err != nil {
			return nil, err
		}
		if decided != nil {
			return s.applyDecision(ctx, connID, project, g, *decided, req)
		}
	}

	return jsonResult(pendingApproval{
		RequestID: a.ID,
		Status:    store.ApprovalPending,
		Action:    a.Action,
		Targets:   a.Targets,
		Impact:    a.Impact,
		Diff:      a.Diff,
		ExpiresAt: time.Unix(a.ExpiresAt, 0).UTC().Format(time.RFC3339),
		NextStep: "The owner has to confirm this in the Cyrene Bridge panel. " +
			"Tell the user what is waiting, then call approval_status with this request_id to collect the result. " +
			"Do not retry the same call.",
	}, false), nil
}

// waitForDecision polls for a decision until the window closes. Polling is
// simpler than a per-request channel and costs one indexed query per second.
func (s *Server) waitForDecision(ctx context.Context, id string, window time.Duration) (*store.Approval, error) {
	deadline := time.Now().Add(window)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, nil // the caller reports pending; the record survives
		case <-ticker.C:
			a, err := s.store.GetApproval(ctx, id)
			if err != nil {
				return nil, nil
			}
			if a.Status != store.ApprovalPending {
				return a, nil
			}
			if time.Now().After(deadline) {
				return nil, nil
			}
		}
	}
}

// applyDecision runs or refuses the action according to what the owner chose.
//
// A decision is not a grant: it authorises this request, which was created
// under a policy revision that has since been checked for staleness. Running
// the action happens here, after the decision, so nothing executes before the
// owner has seen it.
func (s *Server) applyDecision(ctx context.Context, connID, project string, g *gate, a store.Approval, req approvalRequest) (*mcp.CallToolResult, error) {
	switch a.Status {
	case store.ApprovalApproved:
		// fall through to execution
	case store.ApprovalDenied:
		s.auditRisk(ctx, connID, project, req.Action, req.PermKey, req.Risk, "targets="+fmt.Sprint(len(req.Targets)), "denied", a.ID)
		return jsonResult(map[string]any{
			"status": "denied", "tool": req.Action, "request_id": a.ID,
			"decision": a.Decision,
			"message":  "The owner refused this change.",
			"next_step": "Do not retry the same call. Ask the user what they want instead, " +
				"or continue with something that does not need this permission.",
		}, true), nil
	case store.ApprovalStale:
		return jsonResult(map[string]any{
			"status": "stale", "tool": req.Action, "request_id": a.ID,
			"message":   "The permission for this workspace changed while the request was waiting.",
			"next_step": "Call the tool again so the decision is made against the current permission.",
		}, true), nil
	case store.ApprovalExpired:
		return jsonResult(map[string]any{
			"status": "expired", "tool": req.Action, "request_id": a.ID,
			"message":   "Nobody answered this request in time.",
			"next_step": "Ask the user whether they still want it, then call the tool again.",
		}, true), nil
	default:
		return jsonResult(pendingApproval{
			RequestID: a.ID, Status: a.Status, Action: a.Action,
			Targets: a.Targets, Impact: a.Impact, Diff: a.Diff,
			NextStep: "The request is still waiting for the owner. Call approval_status with this request_id.",
		}, false), nil
	}

	// Approved. Claim the request before running it, so a request that timed
	// out inside its turn and is collected later through approval_status
	// cannot be carried out twice.
	claimed, err := s.store.ClaimApproved(ctx, a.ID)
	if err != nil {
		if errors.Is(err, store.ErrAlreadyClaimed) {
			return jsonResult(map[string]any{
				"status": "executing", "tool": req.Action, "request_id": a.ID,
				"message":   "this request is already being carried out",
				"next_step": "Call approval_status with this request_id to collect the result.",
			}, false), nil
		}
		return nil, fmt.Errorf("the request could not be claimed: %w", err)
	}
	run, ok := s.actions[claimed.Action]
	if !ok {
		_ = s.store.FailExecution(ctx, claimed.ID, "no such action in this build")
		return jsonResult(map[string]any{
			"status": "error", "tool": req.Action,
			"message":   "this build cannot carry out that action",
			"next_step": "Report this to the user.",
		}, true), nil
	}
	// The permission is checked again here, against the policy as it is now
	// rather than as it was when the request was created. A grant can be
	// revoked while the turn is waiting for the owner, and an approval must
	// not outlive the permission it was granted under.
	fresh, err := s.checkGate(ctx, connID, project, claimed.PermissionKey, claimed.Action)
	if err != nil {
		_ = s.store.FailExecution(ctx, claimed.ID, "the permission was withdrawn before the change ran")
		s.auditRisk(ctx, connID, project, req.Action, req.PermKey, req.Risk,
			"permission withdrawn", "denied", a.ID)
		return jsonResult(map[string]any{
			"status": "denied", "tool": req.Action, "request_id": a.ID,
			"message":   "The permission for this workspace was withdrawn before the change could run.",
			"next_step": "Ask the owner to grant it again, then call the tool once more.",
		}, true), nil
	}
	res, err := run(ctx, s, connID, project, fresh, *claimed)
	if err != nil {
		_ = s.store.FailExecution(ctx, claimed.ID, safeErrorText(err))
		s.auditRisk(ctx, connID, project, req.Action, req.PermKey, req.Risk, "execution failed", "error", a.ID)
		return toolError(req.Action, err), nil
	}
	// An action that reports IsError did not make the change. Recording it as
	// executed would tell the model the opposite of what happened.
	if res != nil && res.IsError {
		reason := "the change could not be carried out"
		if len(res.Content) > 0 {
			if tc, ok := res.Content[0].(*mcp.TextContent); ok {
				reason = tc.Text
			}
		}
		_ = s.store.FailExecution(ctx, claimed.ID, reason)
		s.auditRisk(ctx, connID, project, req.Action, req.PermKey, req.Risk,
			"action reported a failure", "error", a.ID)
		// The action's own result is returned unchanged: it already says what
		// went wrong and what to do next.
		return res, nil
	}
	// The result is stored so approval_status can hand it back later.
	if body, mErr := json.Marshal(res); mErr == nil {
		_ = s.store.CompleteExecution(ctx, claimed.ID, string(body))
	}
	s.auditRisk(ctx, connID, project, req.Action, req.PermKey, req.Risk, "approved and executed", "executed", a.ID)
	return res, nil
}

// actionFunc carries out an approved request. The table keeps execution in
// one place, after the decision, rather than inside each handler.
type actionFunc func(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error)

// auditRisk records a call that carries a risk level.
func (s *Server) auditRisk(ctx context.Context, connID, workspaceID, tool, permKey, risk, argsSummary, outcome, approvalID string) {
	if connID == "" {
		return
	}
	if len(argsSummary) > maxAuditSummary {
		argsSummary = argsSummary[:maxAuditSummary]
	}
	_ = s.store.Audit(ctx, store.AuditEntry{
		ConnectionID:  connID,
		WorkspaceID:   workspaceID,
		Tool:          tool,
		PermissionKey: permKey,
		Risk:          risk,
		ArgsSummary:   argsSummary,
		Outcome:       outcome,
		ApprovalID:    approvalID,
	})
}

// executeApproved carries out a request the owner approved, claiming it first
// so it runs at most once.
//
// It is shared by the same-turn path and by approval_status: a request whose
// turn timed out before the decision is executed when the model comes back for
// it, rather than being reported as approved with nothing done.
func (s *Server) executeApproved(ctx context.Context, connID string, a store.Approval) (any, error) {
	claimed, err := s.store.ClaimApproved(ctx, a.ID)
	if err != nil {
		if errors.Is(err, store.ErrAlreadyClaimed) {
			return nil, nil
		}
		return nil, err
	}
	run, ok := s.actions[claimed.Action]
	if !ok {
		_ = s.store.FailExecution(ctx, claimed.ID, "no such action in this build")
		return nil, fmt.Errorf("this build cannot carry out %q", claimed.Action)
	}
	// The gate is checked again at execution time: an approval is permission to
	// make this change, not to act under a grant that has since been revoked.
	g, err := s.checkGate(ctx, connID, claimed.WorkspaceID, claimed.PermissionKey, claimed.Action)
	if err != nil {
		_ = s.store.FailExecution(ctx, claimed.ID, safeErrorText(err))
		return nil, err
	}
	res, err := run(ctx, s, connID, claimed.WorkspaceID, g, *claimed)
	if err != nil {
		_ = s.store.FailExecution(ctx, claimed.ID, safeErrorText(err))
		s.auditRisk(ctx, connID, claimed.WorkspaceID, claimed.Action, claimed.PermissionKey,
			claimed.Risk, "execution failed", "error", claimed.ID)
		return nil, err
	}
	// An action reports its own failure through IsError: a save_conflict, a
	// patch that no longer applies, a git command that exited non-zero. Those
	// must not be recorded as executed and handed back under a success
	// envelope, or the model is told the change was made when it was not.
	if res != nil && res.IsError {
		reason := "the change could not be carried out"
		if len(res.Content) > 0 {
			if tc, ok := res.Content[0].(*mcp.TextContent); ok {
				reason = tc.Text
			}
		}
		_ = s.store.FailExecution(ctx, claimed.ID, reason)
		s.auditRisk(ctx, connID, claimed.WorkspaceID, claimed.Action, claimed.PermissionKey,
			claimed.Risk, "action reported a failure", "error", claimed.ID)
		return rawJSON(reason), errActionFailed
	}
	body, mErr := json.Marshal(res)
	if mErr != nil {
		_ = s.store.FailExecution(ctx, claimed.ID, "the result could not be stored")
		return nil, fmt.Errorf("the result could not be stored: %w", mErr)
	}
	if err := s.store.CompleteExecution(ctx, claimed.ID, string(body)); err != nil {
		return nil, fmt.Errorf("the result could not be recorded: %w", err)
	}
	s.auditRisk(ctx, connID, claimed.WorkspaceID, claimed.Action, claimed.PermissionKey,
		claimed.Risk, "approved and executed", "executed", claimed.ID)
	return rawJSON(string(body)), nil
}

// errActionFailed reports that an approved action ran but did not succeed.
var errActionFailed = errors.New("the approved change could not be carried out")
