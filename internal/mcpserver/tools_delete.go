package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A deleted file is moved into the state directory's trash rather than
// unlinked, so a wrong deletion can be undone from the panel or by
// restore_file. Nothing is destroyed by a tool call.

func (s *Server) registerDeleteTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "delete_file",
		Title: "Delete file",
		Description: "Move a file in a workspace to the bridge's trash, where it can be restored. " +
			"Nothing is destroyed: call list_trash to see what was deleted and restore_file to put a file back. " +
			"Pass a reason so the owner can judge the deletion on the approval card. " +
			"The owner confirms the deletion in the Cyrene Bridge panel before it happens.",
		Annotations: destructiveAnnotations("Delete file"),
	}, s.handleDeleteFile)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "list_trash",
		Title:       "List trash",
		Description: "List the files this workspace has deleted and that can still be restored, with their original paths and the time they were deleted. Nothing is modified.",
		Annotations: readOnlyAnnotations("List trash"),
	}, s.handleListTrash)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "restore_file",
		Title: "Restore file",
		Description: "Put a deleted file back where it was, using the trash_id from list_trash. " +
			"The owner confirms the restore in the Cyrene Bridge panel before it happens.",
		Annotations: writeAnnotations("Restore file"),
	}, s.handleRestoreFile)
}

// destructiveAnnotations marks a tool that removes something. The platform
// treats a missing annotation as most dangerous, so every field is explicit.
func destructiveAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: new(true),
		OpenWorldHint:   new(false),
		IdempotentHint:  false,
	}
}

// trashRoot is where deleted files go, one directory per workspace.
func (s *Server) trashRoot(workspaceID string) string {
	return filepath.Join(s.cfg.DataDir, "trash", workspaceID)
}

type deleteFileInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Path    string `json:"path" jsonschema:"file path relative to the workspace root"`
	Reason  string `json:"reason" jsonschema:"why this file is being deleted; shown to the owner on the approval card"`
}

func (s *Server) handleDeleteFile(ctx context.Context, req *mcp.CallToolRequest, in deleteFileInput) (*mcp.CallToolResult, any, error) {
	const tool = "delete_file"
	connID := connectionID(req)
	g, err := s.checkGate(ctx, connID, in.Project, store.PermDelete, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return toolError(tool, fmt.Errorf("%w: path is empty", workspace.ErrInvalidPath)), nil, nil
	}
	if strings.TrimSpace(in.Reason) == "" {
		return toolError(tool, errors.New("reason is required: the owner decides on the deletion from it")), nil, nil
	}

	abs, err := g.guard.Resolve(in.Path)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, err), nil, nil
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "rejected")
		return toolError(tool, errors.New("only a regular file can be deleted; a directory is not removed by this tool")), nil, nil
	}
	rel := relTo(g.guard.Root(), abs)

	if g.decision == policy.Allow {
		out, err := s.moveToTrash(ctx, in.Project, rel, abs)
		if err != nil {
			s.audit(ctx, connID, in.Project, tool, "path="+rel, "error")
			return toolError(tool, err), nil, nil
		}
		s.auditRisk(ctx, connID, in.Project, tool, store.PermDelete, "high", "path="+rel, "executed", "")
		return jsonResult(out, false), nil, nil
	}

	payload := deletePayload{Path: rel, Reason: in.Reason}
	res, err := s.requestApproval(ctx, connID, in.Project, g, approvalRequest{
		Action:  tool,
		PermKey: store.PermDelete,
		Risk:    "high",
		Targets: []string{rel},
		Payload: payload,
		Impact:  fmt.Sprintf("moves %s to the trash (%d bytes); it can be restored", rel, info.Size()),
		// A destructive action never offers allow_all: a deletion that became
		// permanent permission would be one click from a mistake.
		Options: []string{store.ApprovalAllowOnce, store.ApprovalDeny},
	})
	if err != nil {
		return toolError(tool, err), nil, nil
	}
	return res, nil, nil
}

type deletePayload struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type deleteOutcome struct {
	Path      string `json:"path"`
	TrashID   string `json:"trash_id"`
	Size      int64  `json:"size"`
	Reason    string `json:"reason,omitempty"`
	DeletedAt int64  `json:"deleted_at"`
	// Restorable tells the model the file is not gone.
	Restorable bool `json:"restorable"`
}

// moveToTrash moves a file into the state directory and records it. The
// destination is on the same volume as the workspace only by accident, so the
// move falls back to a copy when a rename across volumes is refused.
func (s *Server) moveToTrash(ctx context.Context, workspaceID, rel, abs string) (deleteOutcome, error) {
	info, err := os.Stat(abs)
	if err != nil {
		return deleteOutcome{}, fmt.Errorf("the file could not be read: %w", err)
	}
	id, err := randomTrashID()
	if err != nil {
		return deleteOutcome{}, err
	}
	dir := s.trashRoot(workspaceID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return deleteOutcome{}, fmt.Errorf("the trash directory could not be created: %w", err)
	}
	dest := filepath.Join(dir, id+"-"+filepath.Base(abs))
	if err := moveFile(abs, dest); err != nil {
		return deleteOutcome{}, err
	}
	entry := store.TrashEntry{
		ID: id, WorkspaceID: workspaceID, OrigPath: rel,
		TrashPath: dest, DeletedAt: time.Now().Unix(),
	}
	if err := s.store.InsertTrash(ctx, entry); err != nil {
		// The file has moved but the record failed: put it back rather than
		// leave a file in the trash that nothing can restore.
		_ = moveFile(dest, abs)
		return deleteOutcome{}, fmt.Errorf("the deletion could not be recorded: %w", err)
	}
	return deleteOutcome{
		Path: rel, TrashID: id, Size: info.Size(),
		DeletedAt: entry.DeletedAt, Restorable: true,
	}, nil
}

// moveFile renames, falling back to a streamed copy when the rename crosses a
// volume boundary.
//
// The fallback streams rather than reading the whole file, because on Windows a
// workspace on a different volume than the state directory makes the rename
// fail every time: that is the normal path, not the rare one, and a
// multi-gigabyte file would otherwise be loaded into memory.
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("the file could not be read: %w", err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("the file could not be moved: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("the file could not be copied: %w", err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("the copy could not be flushed: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("the copy could not be closed: %w", err)
	}
	if err := os.Remove(src); err != nil {
		// The copy exists but the original does not go away. Remove the copy
		// so the trash does not hold a file nothing can restore.
		_ = os.Remove(dst)
		return fmt.Errorf("the original could not be removed after the copy: %w", err)
	}
	return nil
}

func runDeleteFile(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p deletePayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	abs, err := g.guard.Resolve(p.Path)
	if err != nil {
		return nil, err
	}
	out, err := s.moveToTrash(ctx, project, p.Path, abs)
	if err != nil {
		return nil, err
	}
	out.Reason = p.Reason
	return jsonResult(out, false), nil
}

type listTrashInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
}

func (s *Server) handleListTrash(ctx context.Context, req *mcp.CallToolRequest, in listTrashInput) (*mcp.CallToolResult, any, error) {
	const tool = "list_trash"
	connID := connectionID(req)
	if _, _, err := s.resolveWorkspace(ctx, connID, in.Project, tool); err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	entries, err := s.store.ListTrash(ctx, in.Project)
	if err != nil {
		return toolError(tool, fmt.Errorf("the trash could not be read: %w", err)), nil, nil
	}
	s.audit(ctx, connID, in.Project, tool, fmt.Sprintf("entries=%d", len(entries)), "executed")
	if entries == nil {
		entries = []store.TrashEntry{}
	}
	return jsonResult(map[string]any{"project": in.Project, "entries": entries}, false), nil, nil
}

type restoreFileInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	TrashID string `json:"trash_id" jsonschema:"the id from list_trash"`
}

func (s *Server) handleRestoreFile(ctx context.Context, req *mcp.CallToolRequest, in restoreFileInput) (*mcp.CallToolResult, any, error) {
	const tool = "restore_file"
	connID := connectionID(req)
	g, err := s.checkGate(ctx, connID, in.Project, store.PermDelete, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	entry, err := s.store.GetTrash(ctx, in.TrashID)
	if err != nil || entry.WorkspaceID != in.Project {
		s.audit(ctx, connID, in.Project, tool, "trash_id="+in.TrashID, "rejected")
		return toolError(tool, errors.New("no such trash entry for this workspace")), nil, nil
	}

	// The original path is re-resolved against the workspace, so a trash entry
	// cannot be used to write outside it even if the record were tampered with.
	dest, err := resolveForCreate(g.guard, entry.OrigPath)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+entry.OrigPath, "error")
		return toolError(tool, err), nil, nil
	}

	if g.decision == policy.Allow {
		if err := s.restoreFromTrash(dest, entry); err != nil {
			return toolError(tool, err), nil, nil
		}
		_ = s.store.DeleteTrash(ctx, entry.ID)
		s.auditRisk(ctx, connID, in.Project, tool, store.PermDelete, "normal", "path="+entry.OrigPath, "executed", "")
		return jsonResult(map[string]any{"restored": entry.OrigPath, "trash_id": entry.ID}, false), nil, nil
	}

	res, err := s.requestApproval(ctx, connID, in.Project, g, approvalRequest{
		Action:  tool,
		PermKey: store.PermDelete,
		Risk:    "high",
		Targets: []string{entry.OrigPath},
		Payload: restorePayload{TrashID: entry.ID},
		Impact:  fmt.Sprintf("puts %s back where it was", entry.OrigPath),
		// A restore runs under the delete key, so offering "allow all" here
		// would let one click turn every future deletion into an unconfirmed
		// one. Only this request is approved.
		Options: []string{store.ApprovalAllowOnce, store.ApprovalDeny},
	})
	if err != nil {
		return toolError(tool, err), nil, nil
	}
	return res, nil, nil
}

type restorePayload struct {
	TrashID string `json:"trash_id"`
}

// restoreFromTrash puts a file back, refusing to overwrite something that has
// appeared at the original path in the meantime.
//
// The source path is checked against this workspace's trash directory rather
// than trusted from the record: a tampered row must not turn a restore into a
// way to move an arbitrary file into the workspace.
func (s *Server) restoreFromTrash(dest string, entry *store.TrashEntry) error {
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("%s already exists, so the file was not restored", entry.OrigPath)
	}
	root := s.trashRoot(entry.WorkspaceID)
	src := filepath.Clean(entry.TrashPath)
	if !strings.EqualFold(src, root) && !strings.HasPrefix(strings.ToLower(src), strings.ToLower(root)+string(filepath.Separator)) {
		return fmt.Errorf("the trash entry does not point into this workspace's trash")
	}
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("the trashed file is gone: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("the directory could not be created: %w", err)
	}
	return moveFile(src, dest)
}

func runRestoreFile(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p restorePayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	entry, err := s.store.GetTrash(ctx, p.TrashID)
	if err != nil || entry.WorkspaceID != project {
		return nil, errors.New("the trash entry is gone")
	}
	dest, err := resolveForCreate(g.guard, entry.OrigPath)
	if err != nil {
		return nil, err
	}
	if err := s.restoreFromTrash(dest, entry); err != nil {
		return nil, err
	}
	_ = s.store.DeleteTrash(ctx, entry.ID)
	return jsonResult(map[string]any{"restored": entry.OrigPath, "trash_id": entry.ID}, false), nil
}
