package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Limits on what one write may touch.
const (
	// maxWriteBytes bounds a single file's new content.
	maxWriteBytes = 1 << 20 // 1 MiB
	// maxDiffBytes bounds the diff shown on the approval card and returned to
	// the model. A larger change is summarised by its line counts.
	maxDiffBytes = 64 << 10
	// maxPatchFiles caps the batch write tools.
	maxPatchFiles = 20
)

// fileState is what the caller last saw of a file, so a write can tell whether
// someone else changed it in the meantime.
type fileState struct {
	Exists bool   `json:"exists"`
	Size   int64  `json:"size"`
	MTimNS int64  `json:"mtime_ns"`
	Hash   string `json:"hash"`
}

// snapshotFile records a file's state. A missing file is a state too: writing
// a new file must fail if someone created it first.
// maxHashBytes bounds the file size whose state carries a content hash. Past
// it the state falls back to size and modification time, so a range read of a
// 20 MB log does not read the whole file just to describe it.
const maxHashBytes = 1 << 20 // 1 MiB

func snapshotFile(path string) (fileState, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fileState{Exists: false}, nil
		}
		return fileState{}, err
	}
	return snapshotFileBounded(path, info)
}

// snapshotFileBounded is snapshotFile with the caller's FileInfo, so a reader
// that already stat'ed the file does not do it twice.
func snapshotFileBounded(path string, info os.FileInfo) (fileState, error) {
	if !info.Mode().IsRegular() {
		return fileState{}, fmt.Errorf("not a regular file")
	}
	st := fileState{Exists: true, Size: info.Size(), MTimNS: info.ModTime().UnixNano()}
	if info.Size() > maxHashBytes {
		// No hash: sameAs falls back to size and mtime for this file.
		return st, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fileState{}, err
	}
	sum := sha256.Sum256(data)
	st.Hash = hex.EncodeToString(sum[:])
	return st, nil
}

// sameAs reports whether the file still matches a recorded state.
func (f fileState) sameAs(other fileState) bool {
	if f.Exists != other.Exists {
		return false
	}
	if !f.Exists {
		return true
	}
	// A state without a hash was taken for a file past the hashing limit, so
	// size and modification time are what there is to compare. Both sides must
	// be in the same mode, otherwise a hashed state would be compared against
	// an unhashed one by size alone.
	if f.Hash == "" || other.Hash == "" {
		return f.Hash == other.Hash && f.Size == other.Size && f.MTimNS == other.MTimNS
	}
	return f.Hash == other.Hash
}

// writeOutcome is what a completed write reports.
type writeOutcome struct {
	Path      string `json:"path"`
	Created   bool   `json:"created"`
	Bytes     int    `json:"bytes"`
	Added     int    `json:"added_lines"`
	Removed   int    `json:"removed_lines"`
	Diff      string `json:"diff,omitempty"`
	Truncated bool   `json:"diff_truncated,omitempty"`
}

// planWrite computes what a write would do without touching the file. It is
// what the approval card shows, and it is recomputed after the decision so the
// thing that runs is the thing that was approved.
type writePlan struct {
	Path     string
	Abs      string
	Before   string
	After    string
	Created  bool
	Added    int
	Removed  int
	Diff     string
	Conflict bool
	// Current is the file's state at plan time, shown in a conflict so the
	// model can decide what to do without a second read.
	Current string
}

// buildWritePlan resolves the path and computes the diff for a whole-file
// write.
func buildWritePlan(g *workspace.Guard, rel, content string, expected *fileState) (*writePlan, error) {
	if len(content) > maxWriteBytes {
		return nil, fmt.Errorf("the new content is %d bytes; the limit is %d", len(content), maxWriteBytes)
	}
	abs, err := g.Resolve(rel)
	if err != nil {
		// A path that does not exist yet is a new file: Resolve reports it as
		// missing, so the parent is checked instead.
		if !errors.Is(err, workspace.ErrNotFound) {
			return nil, err
		}
		abs, err = resolveForCreate(g, rel)
		if err != nil {
			return nil, err
		}
	}

	before, exists, err := readForPlan(abs)
	if err != nil {
		return nil, err
	}
	plan := &writePlan{Path: rel, Abs: abs, Before: before, After: content, Created: !exists}

	// A caller that read the file first passes what it saw. If the file has
	// changed since, the write is refused with the current content rather than
	// silently overwriting someone else's work.
	if expected != nil {
		now, err := snapshotFile(abs)
		if err != nil {
			return nil, err
		}
		if !expected.sameAs(now) {
			plan.Conflict = true
			plan.Current = before
			return plan, nil
		}
	}
	plan.Added, plan.Removed = countLineDelta(before, content)
	plan.Diff = unifiedDiff(rel, before, content)
	return plan, nil
}

// resolveForCreate resolves a path that does not exist yet, by resolving its
// parent and re-appending the final component. The parent must already exist
// and be inside the workspace, so a write can never create a directory tree
// outside it.
func resolveForCreate(g *workspace.Guard, rel string) (string, error) {
	clean := filepath.Clean(rel)
	if filepath.IsAbs(clean) {
		return "", fmt.Errorf("%w: an absolute path cannot be created", workspace.ErrInvalidPath)
	}
	dir, base := filepath.Split(clean)
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("%w: %q is not a file name", workspace.ErrInvalidPath, rel)
	}
	parent := strings.TrimSuffix(dir, string(filepath.Separator))
	if parent == "" {
		parent = "."
	}
	resolvedParent, err := g.Resolve(parent)
	if err != nil {
		return "", fmt.Errorf("the directory %q does not exist or is not readable: %w", parent, err)
	}
	info, err := os.Stat(resolvedParent)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", parent)
	}
	dest := filepath.Join(resolvedParent, base)
	// The path does not exist yet, so Resolve never saw it and its protected
	// check never ran. Without this a write could create a .git entry in a
	// workspace that is not a repository, redirecting every git tool at
	// another repository.
	if err := g.IsProtected(dest); err != nil {
		return "", err
	}
	return dest, nil
}

// readForPlan loads the current content of a file that is about to be
// rewritten. A file that does not exist yet is not an error.
func readForPlan(abs string) (content string, exists bool, err error) {
	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("not a regular file")
	}
	if info.Size() > maxWriteBytes {
		return "", false, fmt.Errorf("the existing file is %d bytes; the limit for a rewrite is %d", info.Size(), maxWriteBytes)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", false, err
	}
	return string(data), true, nil
}

// applyWrite performs a planned write. It writes to a temporary file in the
// same directory and renames it into place, so a failure halfway leaves the
// original intact rather than a truncated file.
func applyWrite(plan *writePlan) error {
	if plan.Conflict {
		return errSaveConflict
	}
	dir := filepath.Dir(plan.Abs)
	tmp, err := os.CreateTemp(dir, ".cyrene-bridge-*")
	if err != nil {
		return fmt.Errorf("the file could not be created: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.WriteString(plan.After); err != nil {
		tmp.Close()
		return fmt.Errorf("the file could not be written: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("the file could not be flushed: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("the file could not be closed: %w", err)
	}
	if err := os.Rename(tmpName, plan.Abs); err != nil {
		return fmt.Errorf("the file could not be replaced: %w", err)
	}
	return nil
}

// errSaveConflict reports that the file changed since the model read it.
var errSaveConflict = errors.New("the file changed on disk since it was read")

// countLineDelta reports how many lines a change adds and removes.
//
// The common prefix and the common suffix are both elided, so one line
// changed in the middle of a 1000-line file reports +1/-1 rather than
// +991/-991. Without the suffix the card would describe every change as a
// rewrite of everything after it, which is not what the owner is approving.
func countLineDelta(before, after string) (added, removed int) {
	if before == after {
		return 0, 0
	}
	oldLines := splitLines(before)
	newLines := splitLines(after)

	start := 0
	for start < len(oldLines) && start < len(newLines) && oldLines[start] == newLines[start] {
		start++
	}
	endOld, endNew := len(oldLines), len(newLines)
	for endOld > start && endNew > start && oldLines[endOld-1] == newLines[endNew-1] {
		endOld--
		endNew--
	}
	removed = endOld - start
	added = endNew - start
	return added, removed
}

// unifiedDiff renders a whole-file change in unified format, truncated to
// maxDiffBytes. A large change is reported by its counts rather than by a diff
// too big to read.
//
// A change that only adds or removes the final newline produces no differing
// lines, so it would render as a hunk with nothing in it — a card asking the
// owner to approve an invisible modification. The newline state is therefore
// stated explicitly, as git does with its own marker.
func unifiedDiff(path, before, after string) string {
	if before == after {
		// A write that changes nothing still rewrites the file, and the card
		// has to say so rather than showing an empty diff.
		return fmt.Sprintf("--- a/%s\n+++ b/%s\n@@ no change @@\n", path, path)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
	oldLines := splitLines(before)
	newLines := splitLines(after)
	oldFinal := strings.HasSuffix(before, "\n")
	newFinal := strings.HasSuffix(after, "\n")
	if oldFinal != newFinal {
		if !oldFinal {
			b.WriteString("\\ No newline at end of file in a/" + path + "\n")
		}
		if !newFinal {
			b.WriteString("\\ No newline at end of file in b/" + path + "\n")
		}
	}

	// Common prefix and suffix are elided, so the hunks start where the change
	// actually is.
	start := 0
	for start < len(oldLines) && start < len(newLines) && oldLines[start] == newLines[start] {
		start++
	}
	endOld, endNew := len(oldLines), len(newLines)
	for endOld > start && endNew > start && oldLines[endOld-1] == newLines[endNew-1] {
		endOld--
		endNew--
	}
	ctxStart := start - 3
	if ctxStart < 0 {
		ctxStart = 0
	}
	ctxOldEnd := endOld + 3
	if ctxOldEnd > len(oldLines) {
		ctxOldEnd = len(oldLines)
	}
	ctxNewEnd := endNew + 3
	if ctxNewEnd > len(newLines) {
		ctxNewEnd = len(newLines)
	}
	fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n",
		ctxStart+1, ctxOldEnd-ctxStart, ctxStart+1, ctxNewEnd-ctxStart)
	for _, l := range oldLines[ctxStart:start] {
		fmt.Fprintf(&b, " %s\n", l)
	}
	for _, l := range oldLines[start:endOld] {
		fmt.Fprintf(&b, "-%s\n", l)
	}
	for _, l := range newLines[start:endNew] {
		fmt.Fprintf(&b, "+%s\n", l)
	}
	for _, l := range oldLines[endOld:ctxOldEnd] {
		fmt.Fprintf(&b, " %s\n", l)
	}
	out := b.String()
	if len(out) > maxDiffBytes {
		return out[:maxDiffBytes] + "\n… diff truncated\n"
	}
	return out
}

// ------------------------------------------------------------------- tools

// writeFilePayload is what an approval carries for a whole-file write.
type writeFilePayload struct {
	Path     string     `json:"path"`
	Content  string     `json:"content"`
	Expected *fileState `json:"expected,omitempty"`
	// ExpectedSet records whether the caller supplied a state. A write that
	// supplies none is an overwrite without a check, which the approval card
	// says plainly.
	ExpectedSet bool `json:"expected_set"`
	// Overwrite is re-checked at execution time. Without it, a file created by
	// someone else between the card and the execution would be replaced even
	// though the caller never asked to overwrite anything.
	Overwrite bool `json:"overwrite"`
}

func (s *Server) registerWriteTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "write_file",
		Title: "Write file",
		Description: "Write a text file in a workspace, replacing its whole content, and return a unified diff of the change. " +
			"Pass expected_state from the read_file call you based this on, so a file that changed on disk since you read it is refused instead of overwritten. " +
			"The owner confirms the change in the Cyrene Bridge panel before it is written; when the result says status \"pending\", tell the user and call approval_status with the request_id. " +
			"Use apply_patch for a small change to a large file.",
		Annotations: writeAnnotations("Write file"),
	}, s.handleWriteFile)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "write_project_files",
		Title: "Write several files",
		Description: "Write up to 20 text files in one workspace in a single call, which is cheaper than calling write_file repeatedly. " +
			"Each file is checked and approved on its own; a file that conflicts does not stop the others. " +
			"The owner confirms the changes in the Cyrene Bridge panel before anything is written.",
		Annotations: writeAnnotations("Write several files"),
	}, s.handleWriteProjectFiles)
}

// writeAnnotations is the annotation set every write tool carries. A write is
// additive rather than destructive in the platform's sense: it replaces a
// file's content, which the diff on the approval card makes explicit.
func writeAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: new(false),
		OpenWorldHint:   new(false),
		IdempotentHint:  false,
	}
}

type writeFileInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Path    string `json:"path" jsonschema:"file path relative to the workspace root"`
	Content string `json:"content" jsonschema:"the complete new content of the file"`
	// ExpectedState is what read_file reported for the file, so a concurrent
	// change is caught rather than overwritten.
	ExpectedState *fileState `json:"expected_state,omitempty" jsonschema:"the state read_file reported for this file; pass it so a file that changed on disk since is refused rather than overwritten"`
	Overwrite     bool       `json:"overwrite,omitempty" jsonschema:"replace an existing file; without it, writing over a file that already exists is refused"`
}

func (s *Server) handleWriteFile(ctx context.Context, req *mcp.CallToolRequest, in writeFileInput) (*mcp.CallToolResult, any, error) {
	const tool = "write_file"
	connID := connectionID(req)
	g, err := s.checkGate(ctx, connID, in.Project, store.PermWrite, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return toolError(tool, fmt.Errorf("%w: path is empty", workspace.ErrInvalidPath)), nil, nil
	}

	plan, err := buildWritePlan(g.guard, in.Path, in.Content, in.ExpectedState)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, err), nil, nil
	}
	if plan.Conflict {
		return saveConflict(tool, in.Path, plan), nil, nil
	}
	if !plan.Created && !in.Overwrite {
		return jsonResult(map[string]any{
			"status": "exists", "tool": tool, "path": in.Path,
			"message": "the file already exists and overwrite was not set",
			"next_step": "Read the file first and pass expected_state with overwrite set, " +
				"or use apply_patch to change part of it.",
		}, true), nil, nil
	}

	if g.decision == policy.Allow {
		if err := applyWrite(plan); err != nil {
			s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
			return toolError(tool, err), nil, nil
		}
		s.audit(ctx, connID, in.Project, tool, writeSummary(plan), "executed")
		return jsonResult(writeResult(plan), false), nil, nil
	}

	// ask: nothing is written until the owner decides.
	payload := writeFilePayload{
		Path: in.Path, Content: in.Content, Expected: in.ExpectedState,
		ExpectedSet: in.ExpectedState != nil,
		Overwrite:   in.Overwrite,
	}
	res, err := s.requestApproval(ctx, connID, in.Project, g, approvalRequest{
		Action:  tool,
		PermKey: store.PermWrite,
		Risk:    "normal",
		Targets: []string{in.Path},
		Payload: payload,
		Diff:    plan.Diff,
		Impact:  writeImpact(plan),
		Options: []string{store.ApprovalAllowOnce, store.ApprovalAllowAll, store.ApprovalDeny},
	})
	if err != nil {
		return toolError(tool, err), nil, nil
	}
	return res, nil, nil
}

// runWriteFile carries out an approved write_file. It rebuilds the plan from
// the stored payload, so the file is checked again at execution time: an
// approval is permission to make this change, not to overwrite whatever is
// there now.
func runWriteFile(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p writeFilePayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	plan, err := buildWritePlan(g.guard, p.Path, p.Content, p.Expected)
	if err != nil {
		return nil, err
	}
	if plan.Conflict {
		return saveConflict("write_file", p.Path, plan), nil
	}
	if !plan.Created && !p.Overwrite {
		return jsonResult(map[string]any{
			"status": "exists", "tool": "write_file", "path": p.Path,
			"message": "the file was created by something else after the request was approved, " +
				"and overwrite was not set, so it was not replaced",
			"next_step": "Read the file to see what is there now, then decide whether to overwrite it.",
		}, true), nil
	}
	if err := applyWrite(plan); err != nil {
		return nil, err
	}
	return jsonResult(writeResult(plan), false), nil
}

type writeBatchInput struct {
	Project string            `json:"project" jsonschema:"the workspace name from workspace_status"`
	Files   []writeBatchEntry `json:"files" jsonschema:"the files to write, at most 20"`
	// ExpectedStates maps a path to the state read_file reported for it.
	ExpectedStates map[string]fileState `json:"expected_states,omitempty" jsonschema:"the state read_file reported for each path, so a file that changed on disk since is refused rather than overwritten"`
	Overwrite      bool                 `json:"overwrite,omitempty" jsonschema:"replace existing files"`
}

type writeBatchEntry struct {
	Path    string `json:"path" jsonschema:"file path relative to the workspace root"`
	Content string `json:"content" jsonschema:"the complete new content of the file"`
}

func (s *Server) handleWriteProjectFiles(ctx context.Context, req *mcp.CallToolRequest, in writeBatchInput) (*mcp.CallToolResult, any, error) {
	const tool = "write_project_files"
	connID := connectionID(req)
	g, err := s.checkGate(ctx, connID, in.Project, store.PermWrite, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	if len(in.Files) == 0 {
		return toolError(tool, errors.New("files is required and must name at least one file")), nil, nil
	}
	if len(in.Files) > maxPatchFiles {
		return toolError(tool, fmt.Errorf("files has %d entries; the limit is %d per call", len(in.Files), maxPatchFiles)), nil, nil
	}

	// Plan every file first, so a conflict in one is reported before anything
	// is written.
	var plans []*writePlan
	var approved []writeBatchEntry
	var conflicts []map[string]any
	for _, f := range in.Files {
		var expected *fileState
		if st, ok := in.ExpectedStates[f.Path]; ok {
			expected = &st
		}
		plan, err := buildWritePlan(g.guard, f.Path, f.Content, expected)
		if err != nil {
			conflicts = append(conflicts, map[string]any{"path": f.Path, "error": safeErrorText(err)})
			continue
		}
		if plan.Conflict {
			conflicts = append(conflicts, map[string]any{
				"path": f.Path, "error": "the file changed on disk since it was read",
				"current": truncateForConflict(plan.Current),
			})
			continue
		}
		if !plan.Created && !in.Overwrite {
			conflicts = append(conflicts, map[string]any{
				"path": f.Path, "error": "the file already exists and overwrite was not set",
			})
			continue
		}
		plans = append(plans, plan)
		// Only the files that made it onto the card go into the payload. A
		// payload carrying the refused entries too would let the approved
		// execution write files the owner was never shown.
		approved = append(approved, f)
	}
	if len(plans) == 0 {
		return jsonResult(map[string]any{
			"status": "conflict", "tool": tool, "files": conflicts,
			"message":   "no file could be written",
			"next_step": "Read the files again and retry with the state they have now.",
		}, true), nil, nil
	}

	if g.decision == policy.Allow {
		return batchWriteResult(s, ctx, connID, in.Project, tool, plans, conflicts), nil, nil
	}

	targets := make([]string, 0, len(plans))
	var diff strings.Builder
	added, removed := 0, 0
	for _, p := range plans {
		targets = append(targets, p.Path)
		added += p.Added
		removed += p.Removed
		diff.WriteString(p.Diff)
	}
	payload := writeBatchPayload{Files: approved, Overwrite: in.Overwrite, ExpectedStates: in.ExpectedStates}
	res, err := s.requestApproval(ctx, connID, in.Project, g, approvalRequest{
		Action:  tool,
		PermKey: store.PermWrite,
		Risk:    "normal",
		Targets: targets,
		Payload: payload,
		Diff:    diff.String(),
		Impact:  fmt.Sprintf("writes %d files (+%d / -%d lines)", len(plans), added, removed),
		Options: []string{store.ApprovalAllowOnce, store.ApprovalAllowAll, store.ApprovalDeny},
	})
	if err != nil {
		return toolError(tool, err), nil, nil
	}
	return res, nil, nil
}

// writeBatchPayload is what an approval carries for a batch write.
type writeBatchPayload struct {
	Files          []writeBatchEntry    `json:"files"`
	Overwrite      bool                 `json:"overwrite"`
	ExpectedStates map[string]fileState `json:"expected_states,omitempty"`
}

// runWriteProjectFiles carries out an approved batch write. It rebuilds each
// plan from the stored payload, so every file is checked again at execution
// time rather than trusting the state the approval was created under.
func runWriteProjectFiles(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p writeBatchPayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	var plans []*writePlan
	var conflicts []map[string]any
	for _, f := range p.Files {
		var expected *fileState
		if st, ok := p.ExpectedStates[f.Path]; ok {
			expected = &st
		}
		plan, err := buildWritePlan(g.guard, f.Path, f.Content, expected)
		if err != nil {
			conflicts = append(conflicts, map[string]any{"path": f.Path, "error": safeErrorText(err)})
			continue
		}
		if plan.Conflict {
			conflicts = append(conflicts, map[string]any{
				"path": f.Path, "error": "the file changed on disk since it was read",
				"current": truncateForConflict(plan.Current),
			})
			continue
		}
		plans = append(plans, plan)
	}
	if len(plans) == 0 {
		return jsonResult(map[string]any{
			"status": "conflict", "tool": "write_project_files", "files": conflicts,
			"message":   "every file changed on disk after the request was approved",
			"next_step": "Read the files again and retry.",
		}, true), nil
	}
	return batchWriteResult(s, ctx, connID, project, "write_project_files", plans, conflicts), nil
}

// batchWriteResult applies a set of plans and reports each outcome. A file
// that fails does not stop the others.
func batchWriteResult(s *Server, ctx context.Context, connID, project, tool string, plans []*writePlan, conflicts []map[string]any) *mcp.CallToolResult {
	written := []writeOutcome{}
	failed := append([]map[string]any{}, conflicts...)
	for _, plan := range plans {
		if err := applyWrite(plan); err != nil {
			failed = append(failed, map[string]any{"path": plan.Path, "error": safeErrorText(err)})
			continue
		}
		written = append(written, writeResult(plan))
	}
	s.audit(ctx, connID, project, tool,
		fmt.Sprintf("files=%d written=%d failed=%d", len(plans), len(written), len(failed)), "executed")
	if failed == nil {
		failed = []map[string]any{}
	}
	return jsonResult(map[string]any{
		"project": project, "written": written, "failed": failed,
		"count": len(written), "failed_count": len(failed),
	}, len(written) == 0)
}

// writeSummary is the audit line for a write: the path and the size of the
// change, never the content.
func writeSummary(plan *writePlan) string {
	return fmt.Sprintf("path=%s created=%v +%d -%d", plan.Path, plan.Created, plan.Added, plan.Removed)
}

// writeImpact is the one-line description on the approval card.
func writeImpact(plan *writePlan) string {
	if plan.Created {
		return fmt.Sprintf("creates %s (%d lines)", plan.Path, plan.Added)
	}
	return fmt.Sprintf("modifies %s (+%d / -%d lines)", plan.Path, plan.Added, plan.Removed)
}

func writeResult(plan *writePlan) writeOutcome {
	out := writeOutcome{
		Path: plan.Path, Created: plan.Created, Bytes: len(plan.After),
		Added: plan.Added, Removed: plan.Removed, Diff: plan.Diff,
	}
	if len(plan.Diff) > maxDiffBytes {
		out.Truncated = true
	}
	return out
}

// saveConflict reports that the file changed since the model read it, with
// enough of the current content to decide what to do without a second call.
func saveConflict(tool, path string, plan *writePlan) *mcp.CallToolResult {
	return jsonResult(map[string]any{
		"status": "save_conflict", "tool": tool, "path": path,
		"message": "the file changed on disk after you read it, so it was not written",
		"current": truncateForConflict(plan.Current),
		"next_step": "Read the file again to see what changed, then decide whether to " +
			"reapply your change on top of it. Do not retry the same write unchanged.",
	}, true)
}

// truncateForConflict bounds the current content shown in a conflict, so a
// large file does not flood the response.
func truncateForConflict(content string) string {
	const max = 8 << 10
	if len(content) <= max {
		return content
	}
	return content[:max] + "\n… truncated"
}
