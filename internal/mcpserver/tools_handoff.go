package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// write_handoff replaces a project's handoff note, so another session — an
// editor agent that has run out of quota, or this one after a context reset —
// can pick the work up without the conversation that produced it.
//
// It is a write like any other: it goes through the `write` permission key and
// the approval card shows the diff, because the note is a file in the
// repository. docs/HANDOFF.md §3.
//
// Two things make it different from write_file, and both exist because the
// file is read by something that never saw the conversation:
//
//   - The path is fixed. The model does not choose where the note goes, so it
//     cannot write one somewhere the next session will not look.
//   - The sections are fixed. A note missing "## Next" looks complete to the
//     reader and is not, so a note without the required headings is refused
//     with the list rather than written.

const (
	// maxHandoffBytes bounds a note. docs/HANDOFF.md asks for at most 150
	// lines; this is the byte ceiling that keeps a runaway note from being
	// written at all, well before the approval card would have to render it.
	maxHandoffBytes = 64 << 10
	// maxHandoffLines is the length the note is asked to stay under. It is
	// reported, not enforced: a note slightly over the line is still a better
	// handoff than none, and the model is told so it can trim.
	maxHandoffLines = 150
	// handoffSourceMax bounds the "Updated" line's source, which is a short
	// label and never free text from the conversation.
	handoffSourceMax = 24
)

// handoffSections are the headings every note must carry (docs/HANDOFF.md §2).
// A reader that finds "## Next" missing cannot tell whether the task is
// finished or the note is, so the absence is a failure rather than a style
// choice.
var handoffSections = []string{"Goal", "Done", "Next", "Blockers", "Verify", "Files"}

// handoffTemplate is what a missing note is created from, so the model's first
// write has the shape in front of it rather than only in the error message.
const handoffTemplate = `# Handoff

<!-- Written by write_handoff. Also editable by hand; keep the headings. -->

## Goal

## Done

## Next

## Blockers

## Verify

## Files

## Updated
`

// handoffPayload is what an approval carries for a handoff write.
//
// The note itself is stored as the content, exactly as write_file does, so the
// executed write is the one the card showed.
type handoffPayload struct {
	Content string `json:"content"`
	// Expected and ExpectedSet are the same pair write_file carries: a note
	// that changed on disk between the card and the decision is refused
	// rather than overwritten.
	Expected    *fileState `json:"expected,omitempty"`
	ExpectedSet bool       `json:"expected_set"`
	Overwrite   bool       `json:"overwrite"`
}

type writeHandoffInput struct {
	Project string `json:"project" jsonschema:"the workspace name from workspace_status"`
	Content string `json:"content" jsonschema:"the complete new note, with the headings ## Goal, ## Done, ## Next, ## Blockers, ## Verify, ## Files"`
	// Source names who wrote the note, so the next reader can judge how fresh
	// it is. It is a short label, not a sentence.
	Source        string     `json:"source,omitempty" jsonschema:"who is writing this note, such as gemini or antigravity; a short label"`
	ExpectedState *fileState `json:"expected_state,omitempty" jsonschema:"the state read_handoff reported for the note; pass it so a note that changed on disk since is refused rather than overwritten"`
	Overwrite     bool       `json:"overwrite,omitempty" jsonschema:"replace an existing note; without it, writing over a note that already exists is refused"`
}

func (s *Server) registerHandoffTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "write_handoff",
		Title: "Write handoff",
		Description: "Replace a project's handoff note at .agents/handoff.md, which is what another session reads to pick the work up. " +
			"Write it for a reader with none of this conversation's context: the goal, what is done, what comes next, what is blocked, how to verify and which files matter. " +
			"Call this when a task stage is finished, when the user says they are switching assistants, or before you run out of context. " +
			"The note needs the headings ## Goal, ## Done, ## Next, ## Blockers, ## Verify and ## Files; a note missing one is refused with the list rather than written. " +
			"The owner confirms it in the Cyrene Bridge panel before it is written; when the result says status \"pending\", tell the user and call approval_status with the request_id.",
		Annotations: writeAnnotations("Write handoff"),
	}, s.handleWriteHandoff)
}

// renderHandoff assembles the file from the note and the source label.
//
// The "Updated" line is written by the tool rather than by the model, so the
// timestamp is the real one and the note cannot claim a freshness it does not
// have.
func renderHandoff(content, source string) string {
	content = strings.TrimRight(content, "\r\n \t") + "\n"
	label := sanitiseHandoffSource(source)
	// A note that already carries the heading is replaced below it rather than
	// given a second one, so the file keeps exactly one "## Updated".
	if idx := indexHeading(content, "Updated"); idx >= 0 {
		return content[:idx] + handoffUpdatedLine(label) + "\n"
	}
	return content + "\n" + handoffUpdatedLine(label) + "\n"
}

func handoffUpdatedLine(label string) string {
	return "## Updated\n" + time.Now().Format(time.RFC3339) + " by " + label
}

// indexHeading returns the offset where "## <name>" starts, or -1. A heading
// is only recognised at the start of a line, outside a fenced code block, so a
// note that mentions "## Next" in a sentence or shows it as an example does not
// count. Without the fence check a note could satisfy the section test with a
// code sample and no real section at all.
//
// The offset is tracked while walking rather than searched for afterwards:
// searching for the line's text would find an earlier identical line, and
// replacing from there would truncate the note.
func indexHeading(content, name string) int {
	offset := 0
	inFence := false
	for _, line := range strings.Split(content, "\n") {
		if fence := strings.TrimLeft(line, " \t"); strings.HasPrefix(fence, "```") || strings.HasPrefix(fence, "~~~") {
			inFence = !inFence
			offset += len(line) + 1
			continue
		}
		if !inFence {
			trimmed := strings.TrimRight(line, " \t\r")
			if strings.HasPrefix(trimmed, "## ") &&
				strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")), name) {
				return offset
			}
		}
		offset += len(line) + 1
	}
	return -1
}

// sanitiseHandoffSource keeps the label to one short word of plain text.
//
// The label lands on the "Updated" line of a file the next session reads as
// instructions, so it must not be able to look like markup. Dropping the line
// break is not enough: "gemini\n\n## Updated\n2999" would become the run
// "gemini## Updated2999", which still contains the heading text. The label is
// therefore cut at the first line break and stripped of the characters that
// start a heading or a list, so what survives can only ever read as a name.
func sanitiseHandoffSource(source string) string {
	// Everything after the first line break is discarded rather than joined.
	if i := strings.IndexAny(source, "\r\n"); i >= 0 {
		source = source[:i]
	}
	var b strings.Builder
	for _, r := range source {
		switch {
		case r == '#' || r == '`' || r == '|' || r == '*' || r == '_':
			// Dropped rather than escaped: the line is a label, not prose.
		case r < 0x20 || r == 0x7f:
			// Control characters, including the tab.
		default:
			b.WriteRune(r)
		}
	}
	label := strings.TrimSpace(b.String())
	if label == "" {
		return "bridge"
	}
	if len(label) > handoffSourceMax {
		label = strings.TrimSpace(label[:handoffSourceMax])
	}
	if label == "" {
		return "bridge"
	}
	return label
}

// missingHandoffSections lists the headings the note does not carry.
func missingHandoffSections(content string) []string {
	var missing []string
	for _, name := range handoffSections {
		if indexHeading(content, name) < 0 {
			missing = append(missing, name)
		}
	}
	return missing
}

func (s *Server) handleWriteHandoff(ctx context.Context, req *mcp.CallToolRequest, in writeHandoffInput) (*mcp.CallToolResult, any, error) {
	const tool = "write_handoff"
	connID := connectionID(req)
	g, err := s.checkGate(ctx, connID, in.Project, store.PermWrite, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}

	if len(in.Content) > maxHandoffBytes {
		s.audit(ctx, connID, in.Project, tool, "too_large", "error")
		return jsonResult(map[string]any{
			"status": "too_large", "tool": tool,
			"message": fmt.Sprintf("the note is %d bytes; the limit is %d", len(in.Content), maxHandoffBytes),
			"next_step": fmt.Sprintf("A handoff note is a summary, at most about %d lines. "+
				"Keep the goal, the state, the next step, the blockers, the verification command and the files; "+
				"leave the detail to the files themselves.", maxHandoffLines),
		}, true), nil, nil
	}
	if missing := missingHandoffSections(in.Content); len(missing) > 0 {
		s.audit(ctx, connID, in.Project, tool, "missing_sections="+fmt.Sprint(len(missing)), "error")
		return jsonResult(map[string]any{
			"status": "incomplete", "tool": tool,
			"missing_sections": missing,
			"message":          "the note is missing headings another session needs to pick the work up",
			"next_step": "Add the missing headings and write the whole note again. The file must contain " +
				"## Goal, ## Done, ## Next, ## Blockers, ## Verify and ## Files; use the template below as the shape. " +
				"Write \"none\" under a heading that has nothing to say rather than leaving it out.",
			"template": handoffTemplate,
		}, true), nil, nil
	}

	rendered := renderHandoff(in.Content, in.Source)
	plan, err := buildHandoffPlan(g.guard, rendered, in.ExpectedState)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+handoffPath, "error")
		return toolError(tool, err), nil, nil
	}
	if plan.Conflict {
		return saveConflict(tool, handoffPath, plan), nil, nil
	}
	if !plan.Created && !in.Overwrite {
		return jsonResult(map[string]any{
			"status": "exists", "tool": tool, "path": handoffPath,
			"message": "this project already has a handoff note and overwrite was not set",
			"next_step": "Call read_handoff first, so you can see what the note says now and pass " +
				"expected_state with overwrite set. Replacing a note without reading it loses whatever " +
				"the previous session recorded.",
		}, true), nil, nil
	}

	if g.decision == policy.Allow {
		if err := applyHandoffWrite(plan); err != nil {
			s.audit(ctx, connID, in.Project, tool, "path="+handoffPath, "error")
			return toolError(tool, err), nil, nil
		}
		s.audit(ctx, connID, in.Project, tool, handoffSummary(plan), "executed")
		return jsonResult(handoffResult(plan), false), nil, nil
	}

	payload := handoffPayload{
		Content:     rendered,
		Expected:    in.ExpectedState,
		ExpectedSet: in.ExpectedState != nil,
		Overwrite:   in.Overwrite,
	}
	res, err := s.requestApproval(ctx, connID, in.Project, g, approvalRequest{
		Action:  tool,
		PermKey: store.PermWrite,
		Risk:    "normal",
		Targets: []string{handoffPath},
		Payload: payload,
		Diff:    plan.Diff,
		Impact:  handoffImpact(plan),
		// A handoff note is replaced as a whole by design, so "allow all" would
		// stop the owner seeing what the next session is being told. The
		// existing write_file keeps its allow_all; this one does not.
		Options: []string{store.ApprovalAllowOnce, store.ApprovalDeny},
	})
	if err != nil {
		return toolError(tool, err), nil, nil
	}
	return res, nil, nil
}

// runWriteHandoff carries out an approved handoff write.
//
// The note is rebuilt from the stored payload and the path is resolved again,
// so the file written is the one the card showed even if the workspace changed
// in between.
func runWriteHandoff(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p handoffPayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	plan, err := buildHandoffPlan(g.guard, p.Content, p.Expected)
	if err != nil {
		return nil, err
	}
	if plan.Conflict {
		return saveConflict("write_handoff", handoffPath, plan), nil
	}
	if !plan.Created && !p.Overwrite {
		return jsonResult(map[string]any{
			"status": "exists", "tool": "write_handoff", "path": handoffPath,
			"message": "the note was created by something else after the request was approved, " +
				"and overwrite was not set, so it was not replaced",
			"next_step": "Call read_handoff to see what is there now, then decide whether to replace it.",
		}, true), nil
	}
	if err := applyHandoffWrite(plan); err != nil {
		return nil, err
	}
	return jsonResult(handoffResult(plan), false), nil
}

// buildHandoffPlan resolves the note's path and computes the diff.
//
// It differs from buildWritePlan in one way: the note's directory may not exist
// yet, because a project that has never been handed off has no .agents. The
// directory is created rather than refusing, and only for the fixed path — a
// model cannot ask for an arbitrary directory to be created this way.
func buildHandoffPlan(g *workspace.Guard, content string, expected *fileState) (*writePlan, error) {
	if len(content) > maxHandoffBytes {
		return nil, fmt.Errorf("the note is %d bytes; the limit is %d", len(content), maxHandoffBytes)
	}
	abs, err := g.Resolve(handoffPath)
	if err != nil {
		if !errors.Is(err, workspace.ErrNotFound) {
			return nil, err
		}
		abs, err = resolveHandoffForCreate(g)
		if err != nil {
			return nil, err
		}
	}

	before, exists, err := readForPlan(abs)
	if err != nil {
		return nil, err
	}
	plan := &writePlan{Path: handoffPath, Abs: abs, Before: before, After: content, Created: !exists}
	if expected != nil {
		now, err := snapshotFile(abs)
		if err != nil {
			// The note the caller read is gone. That is a conflict like any
			// other, not a failure to report as an error.
			if os.IsNotExist(err) {
				plan.Conflict = true
				plan.Current = ""
				return plan, nil
			}
			return nil, err
		}
		if !expected.sameAs(now) {
			plan.Conflict = true
			plan.Current = before
			return plan, nil
		}
	}
	plan.Added, plan.Removed = countLineDelta(before, content)
	plan.Diff = unifiedDiff(handoffPath, before, content)
	return plan, nil
}

// resolveHandoffForCreate resolves the note's path when .agents does not exist
// yet. The directory is created under the workspace root, and the path is then
// resolved the same way any new file is: the parent goes through the guard and
// the final component is re-appended, with the protected-path check applied.
//
// Resolving the full path would be wrong here. The guard requires a path to
// exist, and the note is the thing that does not exist yet, so a full Resolve
// reports ErrNotFound for a file this function is about to create.
func resolveHandoffForCreate(g *workspace.Guard) (string, error) {
	dir := filepath.Join(g.Root(), filepath.FromSlash(filepath.Dir(handoffPath)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("the .agents directory could not be created: %w", err)
	}
	return resolveForCreate(g, handoffPath)
}

// applyHandoffWrite writes the note, creating its directory if a concurrent
// writer removed it after the plan was built.
func applyHandoffWrite(plan *writePlan) error {
	if plan.Conflict {
		return errSaveConflict
	}
	if err := os.MkdirAll(filepath.Dir(plan.Abs), 0o755); err != nil {
		return fmt.Errorf("the .agents directory could not be created: %w", err)
	}
	return applyWrite(plan)
}

// handoffSummary is the audit line: the size of the change, never the note's
// text. A handoff note carries the project's state, which is not a secret but
// is not audit material either.
func handoffSummary(plan *writePlan) string {
	return fmt.Sprintf("path=%s created=%v +%d -%d", handoffPath, plan.Created, plan.Added, plan.Removed)
}

func handoffImpact(plan *writePlan) string {
	verb := "替换交接说明"
	if plan.Created {
		verb = "新建交接说明"
	}
	return fmt.Sprintf("%s %s（+%d / -%d 行）", verb, handoffPath, plan.Added, plan.Removed)
}

func handoffResult(plan *writePlan) map[string]any {
	lines := strings.Count(plan.After, "\n")
	out := map[string]any{
		"status":    "written",
		"tool":      "write_handoff",
		"path":      handoffPath,
		"created":   plan.Created,
		"lines":     lines,
		"diff":      plan.Diff,
		"read_with": "read_handoff",
	}
	if lines > maxHandoffLines {
		// Not an error: the note is written, and the reader is told it is
		// longer than the format asks for so it can be trimmed next time.
		out["note"] = fmt.Sprintf("the note is %d lines; the format asks for at most %d, so trim it "+
			"the next time you write one", lines, maxHandoffLines)
	}
	return out
}
