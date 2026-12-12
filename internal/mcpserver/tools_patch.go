package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A unified diff fragment is applied by line position, so it is only safe when
// the context lines still match what the patch was written against. If they do
// not, the patch is refused rather than applied somewhere else.

// patchHunk is one @@ block.
type patchHunk struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
	lines    []patchLine
}

type patchLine struct {
	op   byte // ' ', '-', '+'
	text string
}

// parsePatch reads a unified diff fragment. Header lines before the first @@
// are ignored, so a patch may carry its --- and +++ lines or not. Line counts
// in the @@ header are advisory: each hunk runs until the next @@ or EOF, and
// safety is enforced by exact context matching in applyHunks.
func parsePatch(patch string) ([]patchHunk, error) {
	norm := strings.ReplaceAll(patch, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	lines := strings.Split(norm, "\n")
	var hunks []patchHunk
	var cur *patchHunk

	for i, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		switch {
		case strings.HasPrefix(line, "@@"):
			if cur != nil && len(cur.lines) == 0 {
				return nil, fmt.Errorf("line %d: the previous hunk has no lines", i+1)
			}
			h, err := parseHunkHeader(line)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", i+1, err)
			}
			h.oldCount, h.newCount = 0, 0
			hunks = append(hunks, h)
			cur = &hunks[len(hunks)-1]
		case cur == nil:
			// Text before the first hunk header: a file header or a comment.
			continue
		case strings.HasPrefix(line, "\\"):
			// "\ No newline at end of file" carries no content.
			continue
		case line == "":
			// A blank line inside a hunk body. Editors and chat clients strip
			// the leading space from an empty context line, so treat it as an
			// empty context line.
			cur.lines = append(cur.lines, patchLine{op: ' ', text: ""})
			cur.oldCount++
			cur.newCount++
		default:
			op := line[0]
			if op != ' ' && op != '-' && op != '+' {
				return nil, fmt.Errorf("line %d: a patch line must start with a space, - or +, not %q", i+1, string(op))
			}
			cur.lines = append(cur.lines, patchLine{op: op, text: line[1:]})
			switch op {
			case ' ':
				cur.oldCount++
				cur.newCount++
			case '-':
				cur.oldCount++
			case '+':
				cur.newCount++
			}
		}
	}
	if len(hunks) == 0 {
		return nil, errors.New("the patch has no @@ hunk header")
	}
	if len(hunks[len(hunks)-1].lines) == 0 {
		return nil, errors.New("the last hunk has no lines")
	}
	return hunks, nil
}

// parseHunkHeader reads "@@ -old,count +new,count @@".
func parseHunkHeader(line string) (patchHunk, error) {
	rest := strings.TrimPrefix(line, "@@")
	end := strings.Index(rest, "@@")
	if end < 0 {
		return patchHunk{}, errors.New("the hunk header is not closed with @@")
	}
	fields := strings.Fields(rest[:end])
	if len(fields) < 2 {
		return patchHunk{}, errors.New("the hunk header needs an old and a new range")
	}
	oldStart, oldCount, err := parseRange(fields[0], '-')
	if err != nil {
		return patchHunk{}, err
	}
	newStart, newCount, err := parseRange(fields[1], '+')
	if err != nil {
		return patchHunk{}, err
	}
	return patchHunk{oldStart: oldStart, oldCount: oldCount, newStart: newStart, newCount: newCount}, nil
}

func parseRange(field string, sign byte) (start, count int, err error) {
	if len(field) == 0 || field[0] != sign {
		return 0, 0, fmt.Errorf("range %q must start with %q", field, string(sign))
	}
	body := field[1:]
	count = 1
	if i := strings.IndexByte(body, ','); i >= 0 {
		if count, err = strconv.Atoi(body[i+1:]); err != nil {
			return 0, 0, fmt.Errorf("range %q has a bad count", field)
		}
		body = body[:i]
	}
	if start, err = strconv.Atoi(body); err != nil {
		return 0, 0, fmt.Errorf("range %q has a bad start", field)
	}
	if start < 0 || count < 0 {
		return 0, 0, fmt.Errorf("range %q is negative", field)
	}
	return start, count, nil
}

func hunkExpectedOld(h patchHunk) []string {
	var old []string
	for _, pl := range h.lines {
		if pl.op == ' ' || pl.op == '-' {
			old = append(old, pl.text)
		}
	}
	return old
}

func linesMatchAt(lines []string, idx int, expected []string) bool {
	if idx < 0 || idx+len(expected) > len(lines) {
		return false
	}
	for i, want := range expected {
		if lines[idx+i] != want {
			return false
		}
	}
	return true
}

// applyHunks produces the patched content. Context lines must match verbatim;
// if the declared line number has drifted slightly, the hunk is relocated only
// when its exact context matches a single unique position in the remaining file.
func applyHunks(before string, hunks []patchHunk) (string, int, int, error) {
	lines := splitLines(before)
	eol := "\n"
	if strings.Contains(before, "\r\n") {
		eol = "\r\n"
	}
	hadFinalNewline := strings.HasSuffix(before, "\n")
	var out []string
	pos := 0 // index into lines, 0-based
	added, removed := 0, 0

	for hi, h := range hunks {
		target := h.oldStart - 1
		if target < 0 {
			target = 0
		}
		expectedOld := hunkExpectedOld(h)
		if len(expectedOld) > 0 && (target < pos || !linesMatchAt(lines, target, expectedOld)) {
			var matches []int
			for cand := pos; cand+len(expectedOld) <= len(lines); cand++ {
				if linesMatchAt(lines, cand, expectedOld) {
					matches = append(matches, cand)
				}
			}
			if len(matches) == 1 {
				target = matches[0]
			} else if len(matches) > 1 {
				return "", 0, 0, fmt.Errorf("hunk %d does not apply at line %d, and its context matches %d locations; provide more context or the exact line number", hi+1, h.oldStart, len(matches))
			}
		}
		if target > len(lines) {
			return "", 0, 0, fmt.Errorf("hunk %d starts at line %d, past the end of the file (%d lines)",
				hi+1, h.oldStart, len(lines))
		}
		if target < pos {
			return "", 0, 0, fmt.Errorf("hunk %d overlaps the previous one", hi+1)
		}
		out = append(out, lines[pos:target]...)
		pos = target

		for _, pl := range h.lines {
			switch pl.op {
			case ' ', '-':
				if pos >= len(lines) {
					return "", 0, 0, fmt.Errorf("hunk %d expects line %d, but the file has only %d lines",
						hi+1, pos+1, len(lines))
				}
				if lines[pos] != pl.text {
					return "", 0, 0, fmt.Errorf(
						"hunk %d does not apply: line %d is %q but the patch expects %q",
						hi+1, pos+1, truncateForConflict(lines[pos]), truncateForConflict(pl.text))
				}
				if pl.op == ' ' {
					out = append(out, lines[pos])
				} else {
					removed++
				}
				pos++
			case '+':
				out = append(out, pl.text)
				added++
			}
		}
	}
	out = append(out, lines[pos:]...)

	result := strings.Join(out, eol)
	if len(out) > 0 && hadFinalNewline {
		result += eol
	}
	return result, added, removed, nil
}

// applyPatchPayload is what an approval carries for a patch.
type applyPatchPayload struct {
	Path     string     `json:"path"`
	Patch    string     `json:"patch"`
	Expected *fileState `json:"expected,omitempty"`
}

func (s *Server) registerPatchTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:  "apply_patch",
		Title: "Apply patch",
		Description: "Apply a unified diff fragment to a file, changing only the lines the patch names. " +
			"Prefer this over write_file for a small change to a large file: the context lines have to match exactly, " +
			"so a patch written against a file that has since changed is refused instead of applied in the wrong place. " +
			"Pass expected_state from the read_file call you based the patch on. " +
			"The owner confirms the change in the Cyrene Bridge panel before it is applied.",
		Annotations: writeAnnotations("Apply patch"),
	}, s.handleApplyPatch)
}

type applyPatchInput struct {
	Project       string     `json:"project" jsonschema:"the workspace name from workspace_status"`
	Path          string     `json:"path" jsonschema:"file path relative to the workspace root"`
	Patch         string     `json:"patch" jsonschema:"a unified diff fragment with @@ hunk headers; the context lines must match the file exactly"`
	ExpectedState *fileState `json:"expected_state,omitempty" jsonschema:"the state read_file reported for this file, so a file that changed on disk since is refused rather than patched"`
}

func (s *Server) handleApplyPatch(ctx context.Context, req *mcp.CallToolRequest, in applyPatchInput) (*mcp.CallToolResult, any, error) {
	const tool = "apply_patch"
	connID := connectionID(req)
	g, err := s.checkGate(ctx, connID, in.Project, store.PermWrite, tool)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "{}", "denied")
		return toolError(tool, err), nil, nil
	}
	if strings.TrimSpace(in.Path) == "" {
		return toolError(tool, fmt.Errorf("%w: path is empty", workspace.ErrInvalidPath)), nil, nil
	}

	plan, err := buildPatchPlan(g.guard, in.Path, in.Patch, in.ExpectedState)
	if err != nil {
		s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
		return toolError(tool, err), nil, nil
	}
	if plan.Conflict {
		return saveConflict(tool, in.Path, plan), nil, nil
	}

	if g.decision == policy.Allow {
		if err := applyWrite(plan); err != nil {
			s.audit(ctx, connID, in.Project, tool, "path="+in.Path, "error")
			return toolError(tool, err), nil, nil
		}
		s.audit(ctx, connID, in.Project, tool, writeSummary(plan), "executed")
		return jsonResult(writeResult(plan), false), nil, nil
	}

	payload := applyPatchPayload{Path: in.Path, Patch: in.Patch, Expected: in.ExpectedState}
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

// buildPatchPlan parses a patch and computes the result without touching the
// file.
func buildPatchPlan(g *workspace.Guard, rel, patch string, expected *fileState) (*writePlan, error) {
	if len(patch) > maxWriteBytes {
		return nil, fmt.Errorf("the patch is %d bytes; the limit is %d", len(patch), maxWriteBytes)
	}
	hunks, err := parsePatch(patch)
	if err != nil {
		return nil, fmt.Errorf("the patch could not be read: %w", err)
	}
	abs, err := g.Resolve(rel)
	if err != nil {
		// A patch cannot create a file: there is nothing for its context to
		// match against.
		return nil, fmt.Errorf("the file to patch could not be read: %w", err)
	}
	before, _, err := readForPlan(abs)
	if err != nil {
		return nil, err
	}

	plan := &writePlan{Path: rel, Abs: abs, Before: before}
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

	after, added, removed, err := applyHunks(before, hunks)
	if err != nil {
		return nil, err
	}
	if len(after) > maxWriteBytes {
		return nil, fmt.Errorf("the patched file would be %d bytes; the limit is %d", len(after), maxWriteBytes)
	}
	plan.After = after
	plan.Added, plan.Removed = added, removed
	plan.Diff = unifiedDiff(rel, before, after)
	return plan, nil
}

// runApplyPatch carries out an approved patch. The patch is parsed and applied
// again here, against the file as it is now, so an approval does not become
// permission to patch whatever the file has become.
func runApplyPatch(ctx context.Context, s *Server, connID, project string, g *gate, a store.Approval) (*mcp.CallToolResult, error) {
	var p applyPatchPayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		return nil, fmt.Errorf("the stored request could not be read: %w", err)
	}
	plan, err := buildPatchPlan(g.guard, p.Path, p.Patch, p.Expected)
	if err != nil {
		return nil, err
	}
	if plan.Conflict {
		return saveConflict("apply_patch", p.Path, plan), nil
	}
	if err := applyWrite(plan); err != nil {
		return nil, err
	}
	return jsonResult(writeResult(plan), false), nil
}
