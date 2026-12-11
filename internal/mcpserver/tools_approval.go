package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// approval_status is the only tool that runs without a permission check. It
// has to be reachable from a connection that has none: otherwise the model
// could create a request and never collect the answer.
//
// It is scoped to the connection that created the request, so one connection
// cannot read another's pending changes or their results.

func (s *Server) registerApprovalTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "approval_status",
		Title: "Approval status",
		Description: "Check a request the owner was asked to confirm, and collect its result. " +
			"Call this with the request_id from a result that said status \"pending\". " +
			"A request the owner approved after the turn ended is carried out here, so this call can make the " +
			"change the owner approved; one that was refused says so and changes nothing. " +
			"Call it once per request_id and use the result.",
		// Not read-only: a request approved after its turn timed out is
		// carried out by this call. Declaring it read-only would tell the
		// platform it may be called freely, which is exactly wrong.
		Annotations: &mcp.ToolAnnotations{
			Title:           "Approval status",
			ReadOnlyHint:    false,
			DestructiveHint: new(false),
			OpenWorldHint:   new(false),
			IdempotentHint:  false,
		},
	}, s.handleApprovalStatus)
}

type approvalStatusInput struct {
	RequestID string `json:"request_id" jsonschema:"the request_id from a result that said status pending"`
}

func (s *Server) handleApprovalStatus(ctx context.Context, req *mcp.CallToolRequest, in approvalStatusInput) (*mcp.CallToolResult, any, error) {
	const tool = "approval_status"
	connID := connectionID(req)
	if connID == "" {
		return toolError(tool, errors.New("no connection identity is attached to this call")), nil, nil
	}
	if in.RequestID == "" {
		return toolError(tool, errors.New("request_id is required")), nil, nil
	}

	// A request nobody answered in time is expired before it is read, so the
	// model never sees a pending request that has really lapsed.
	_ = s.store.ExpireApprovals(ctx)

	a, err := s.store.GetApproval(ctx, in.RequestID)
	if err != nil {
		// An unknown id and someone else's id answer the same way: a
		// connection must not be able to probe for other connections'
		// requests by guessing.
		s.audit(ctx, connID, "", tool, "request_id=<unknown>", "denied")
		return jsonResult(map[string]any{
			"status": "unknown", "tool": tool,
			"message":   "no such request for this connection",
			"next_step": "Check the request_id from the pending result. A request belongs to the connection that created it.",
		}, true), nil, nil
	}
	if a.ConnectionID != connID {
		s.audit(ctx, connID, "", tool, "request_id=<other>", "denied")
		return jsonResult(map[string]any{
			"status": "unknown", "tool": tool,
			"message":   "no such request for this connection",
			"next_step": "Check the request_id from the pending result. A request belongs to the connection that created it.",
		}, true), nil, nil
	}

	out := map[string]any{
		"request_id": a.ID,
		"status":     a.Status,
		"action":     a.Action,
		"targets":    a.Targets,
		"impact":     a.Impact,
	}
	if a.Decision != "" {
		out["decision"] = a.Decision
	}

	switch a.Status {
	case store.ApprovalPending:
		out["expires_at"] = time.Unix(a.ExpiresAt, 0).UTC().Format(time.RFC3339)
		out["next_step"] = "The owner has not decided yet. Tell the user what is waiting and check again in a moment; " +
			"do not retry the original call."
	case store.ApprovalApproved:
		// The result is the tool's own output, stored when the action ran, so
		// the model gets the same shape it would have had in the same turn.
		if a.Result != "" {
			out["result"] = rawJSON(a.Result)
			out["next_step"] = "The change was made. Continue from the result."
			break
		}
		// Approved but never carried out: the turn that created it timed out
		// before the owner decided. Carry it out now rather than reporting an
		// approval that did nothing.
		// The action ran and reported its own refusal — a save conflict, a note
		// that appeared without overwrite, a patch that no longer applies. Its
		// result says what went wrong and what to do next, so it is what the
		// model gets. Replacing it with the generic error text loses the one
		// thing the model needs to avoid calling the tool the same way again.
		done, err := s.executeApproved(ctx, connID, *a)
		switch {
		case err != nil && done != nil:
			out["status"] = store.ApprovalFailed
			out["result"] = done
			out["message"] = safeErrorText(err)
			out["next_step"] = "The request was approved but the change was not made. " +
				"Read the result for what went wrong, then decide whether to call the tool again " +
				"with corrected arguments."
		case err != nil:
			out["status"] = store.ApprovalFailed
			out["message"] = safeErrorText(err)
			out["next_step"] = "The request was approved but could not be carried out. " +
				"Read the message, then decide whether to call the tool again with corrected arguments."
		case done == nil:
			// Claimed by someone else, or it lapsed before it could be
			// claimed. Either way nothing ran here, and saying so is what lets
			// the model decide what to do.
			out["message"] = "The request was approved but could not be carried out: it had already lapsed " +
				"or is being carried out elsewhere."
			out["next_step"] = "Call the tool again so a fresh request is created against the current permission."
		default:
			out["result"] = done
			out["next_step"] = "The change was made. Continue from the result."
		}
	case store.ApprovalExecuting:
		out["message"] = "The change is being carried out right now."
		out["next_step"] = "Check again in a moment; do not retry the original call."
	case store.ApprovalFailed:
		out["message"] = "The request was approved but could not be carried out."
		if a.Result != "" {
			out["error"] = rawJSON(a.Result)
		}
		out["next_step"] = "Read the error, then decide whether to call the tool again with corrected arguments."
	case store.ApprovalDenied:
		out["message"] = "The owner refused this change."
		out["next_step"] = "Do not retry the same call. Ask the user what they want instead."
	case store.ApprovalStale:
		out["message"] = "The permission for this workspace changed while the request was waiting."
		out["next_step"] = "Call the tool again so the decision is made against the current permission."
	case store.ApprovalExpired:
		out["message"] = "Nobody answered this request in time."
		out["next_step"] = "Ask the user whether they still want it, then call the tool again."
	}

	s.audit(ctx, connID, a.WorkspaceID, tool, "request_id="+shortRequestID(a.ID), fmt.Sprint(out["status"]))
	// A transient state is not a failure: pending and executing are normal,
	// and flagging them as errors would make the model treat a wait as a
	// broken tool.
	status := fmt.Sprint(out["status"])
	isErr := status != store.ApprovalPending && status != store.ApprovalApproved &&
		status != store.ApprovalExecuting
	return jsonResult(out, isErr), nil, nil
}

// rawJSON lets a stored result travel as JSON rather than as a quoted string.
// A value that is not valid JSON falls back to the text, so a result is never
// lost to a decode error.
func rawJSON(s string) any {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	return v
}

// shortRequestID trims an approval id for the audit line.
func shortRequestID(id string) string {
	if len(id) <= 16 {
		return id
	}
	return id[:16]
}

// randomTrashID returns the id a trashed file is recorded under.
func randomTrashID() (string, error) {
	h, err := util.RandomHex(12)
	if err != nil {
		return "", fmt.Errorf("an id could not be generated: %w", err)
	}
	return "trs_" + h, nil
}
