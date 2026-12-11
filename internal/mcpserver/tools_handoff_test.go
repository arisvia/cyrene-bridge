package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
)

// A complete note is every heading the format asks for, so the tests below are
// about the handoff and not about the validator.
const completeNote = `# Handoff

## Goal
Ship M5.

## Done
- the handoff tools

## Next
- the review

## Blockers
none

## Verify
go test ./...

## Files
- internal/mcpserver/tools_handoff.go
`

func handoffAbs(h *harness) string {
	return filepath.Join(h.root, ".agents", "handoff.md")
}

// newHandoffHarness grants write as ask, which is the state the handoff tool
// is meant to run in: a note is a repository file, so the owner sees the diff.
func newHandoffHarness(t *testing.T) (*harness, *recordingPublisher) {
	t.Helper()
	h, pub := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)
	return h, pub
}

// ------------------------------------------------------------------ gating

// Nothing is written until the owner decides.
func TestWriteHandoffDoesNothingWithoutApproval(t *testing.T) {
	h, pub := newHandoffHarness(t)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote, "source": "gemini",
	})
	if res.IsError {
		t.Fatalf("the pending result must not be an error: %s", payloadText(res))
	}
	if p := payload(t, res); p["status"] != "pending" {
		t.Fatalf("status = %v, want pending", p["status"])
	}
	if _, err := os.Stat(handoffAbs(h)); err == nil {
		t.Error("the note was written before approval")
	}
	if pub.count("approval") != 1 {
		t.Errorf("the panel was notified %d times, want 1", pub.count("approval"))
	}
}

// A connection without write cannot leave a note behind.
func TestWriteHandoffDenied(t *testing.T) {
	h, pub := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	// write stays at its default deny.

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	})
	if !res.IsError {
		t.Fatal("a denied handoff write was accepted")
	}
	if p := payload(t, res); p["status"] != "denied" {
		t.Errorf("status = %v, want denied", p["status"])
	}
	if _, err := os.Stat(handoffAbs(h)); err == nil {
		t.Error("a denied handoff write created the note")
	}
	if pub.count("approval") != 0 {
		t.Error("a denied handoff write created an approval request")
	}
}

// The card offers only allow-once and deny: a note is replaced whole, so a
// standing "allow all" would hide what the next session is being told.
func TestWriteHandoffDoesNotOfferAllowAll(t *testing.T) {
	h, _ := newHandoffHarness(t)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range a.AllowOptions {
		if opt == store.ApprovalAllowAll || opt == store.ApprovalAllowSimilar {
			t.Errorf("the card offered %q; a handoff note must be decided one at a time", opt)
		}
	}
	if len(a.AllowOptions) == 0 {
		t.Error("the card offered no decision at all")
	}
	// The diff is on the card, or the owner is deciding blind.
	if !strings.Contains(a.Diff, "## Goal") {
		t.Errorf("the card's diff does not show the note: %q", a.Diff)
	}
}

// ---------------------------------------------------------------- sections

// A note missing a heading is refused with the list, not written. A reader
// that finds "## Next" missing cannot tell a finished task from a bad note.
func TestANoteMissingASectionIsRefused(t *testing.T) {
	h, pub := newHandoffHarness(t)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj",
		"content": "## Goal\nship it\n\n## Done\n- things\n",
	})
	if !res.IsError {
		t.Fatal("an incomplete note was accepted")
	}
	p := payload(t, res)
	if p["status"] != "incomplete" {
		t.Fatalf("status = %v, want incomplete", p["status"])
	}
	missing, _ := p["missing_sections"].([]any)
	got := map[string]bool{}
	for _, m := range missing {
		got[fmt.Sprint(m)] = true
	}
	for _, want := range []string{"Next", "Blockers", "Verify", "Files"} {
		if !got[want] {
			t.Errorf("missing_sections = %v, want it to name %q", missing, want)
		}
	}
	if got["Goal"] || got["Done"] {
		t.Errorf("missing_sections names a heading the note has: %v", missing)
	}
	if p["template"] == nil {
		t.Error("the refusal carries no template for the model to follow")
	}
	if _, err := os.Stat(handoffAbs(h)); err == nil {
		t.Error("an incomplete note was written")
	}
	if pub.count("approval") != 0 {
		t.Error("an incomplete note created an approval request")
	}
}

// A heading mentioned inside a sentence or a code block is not a heading.
func TestAHeadingInsideTextDoesNotCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"in a sentence", "## Goal\nx\n\n## Done\nx\n\n## Next\nx\n\n## Blockers\nx\n\n## Verify\nx\n\nthe ## Files heading is described here\n"},
		{"indented in a code block", "## Goal\nx\n\n## Done\nx\n\n## Next\nx\n\n## Blockers\nx\n\n## Verify\nx\n\n```\n## Files\n```\n"},
		{"third level", "## Goal\nx\n\n## Done\nx\n\n## Next\nx\n\n## Blockers\nx\n\n## Verify\nx\n\n### Files\nx\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missing := missingHandoffSections(tc.content)
			if len(missing) != 1 || missing[0] != "Files" {
				t.Errorf("missing = %v, want [Files]", missing)
			}
		})
	}
}

// The heading match is case-insensitive and tolerates trailing spaces, because
// a note written by hand should not be refused over a stray space.
func TestHeadingMatchingIsForgiving(t *testing.T) {
	content := "## goal\nx\n\n## DONE  \nx\n\n## Next\nx\n\n## blockers\nx\n\n## Verify\nx\n\n## Files\nx\n"
	if missing := missingHandoffSections(content); len(missing) != 0 {
		t.Errorf("missing = %v, want none", missing)
	}
}

// A note past the byte ceiling is refused rather than written.
func TestAnOversizedNoteIsRefused(t *testing.T) {
	h, _ := newHandoffHarness(t)

	huge := completeNote + strings.Repeat("x", maxHandoffBytes)
	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": huge,
	})
	if !res.IsError {
		t.Fatal("an oversized note was accepted")
	}
	if p := payload(t, res); p["status"] != "too_large" {
		t.Errorf("status = %v, want too_large", p["status"])
	}
	if _, err := os.Stat(handoffAbs(h)); err == nil {
		t.Error("an oversized note was written")
	}
}

// ------------------------------------------------------------------ writing

// An approved note is written, and the tool adds the Updated line itself.
func TestAnApprovedNoteIsWritten(t *testing.T) {
	h, _ := newHandoffHarness(t)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote, "source": "gemini",
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}
	st := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	if p := payload(t, st); p["status"] != "approved" {
		t.Fatalf("status = %v, want approved: %s", p["status"], payloadText(st))
	}

	got := mustRead(t, handoffAbs(h))
	for _, heading := range handoffSections {
		if !strings.Contains(got, "## "+heading) {
			t.Errorf("the written note is missing ## %s", heading)
		}
	}
	if !strings.Contains(got, "## Updated") {
		t.Error("the written note has no Updated line")
	}
	if !strings.Contains(got, "by gemini") {
		t.Errorf("the Updated line does not name the source: %q", got)
	}
	// The timestamp is the tool's, not one the model supplied.
	if !strings.Contains(got, time.Now().Format("2006-01-02")) {
		t.Errorf("the Updated line has no today's date: %q", got)
	}
}

// A project with no .agents directory gets one, so the first handoff does not
// need a separate tool call to make the place for it.
func TestTheNoteDirectoryIsCreated(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	if _, err := os.Stat(filepath.Join(h.root, ".agents")); err == nil {
		t.Fatal("the fixture already has .agents, so the case proves nothing")
	}
	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	})
	if res.IsError {
		t.Fatalf("the first note failed: %s", payloadText(res))
	}
	if p := payload(t, res); p["created"] != true {
		t.Errorf("created = %v, want true", p["created"])
	}
	if _, err := os.Stat(handoffAbs(h)); err != nil {
		t.Errorf("the note was not written: %v", err)
	}
}

// The path is fixed, so the note always lands where read_handoff looks.
func TestTheNoteGoesWhereReadHandoffLooks(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	})
	if res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}
	if p := payload(t, res); p["path"] != handoffPath {
		t.Errorf("path = %v, want %q", p["path"], handoffPath)
	}

	read := call(t, h.client, "read_handoff", map[string]any{"project": "proj"})
	p := payload(t, read)
	if p["exists"] != true {
		t.Fatalf("read_handoff cannot see the note: %s", payloadText(read))
	}
	if !strings.Contains(fmt.Sprint(p["content"]), "Ship M5") {
		t.Errorf("read_handoff did not return the note: %v", p["content"])
	}
}

// ----------------------------------------------------------------- conflicts

// Replacing an existing note needs overwrite, so a note written by the previous
// session is not lost by accident.
func TestReplacingANoteNeedsOverwrite(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	if err := os.MkdirAll(filepath.Join(h.root, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, handoffAbs(h), "## Goal\nold\n")

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	})
	if !res.IsError {
		t.Fatal("an existing note was replaced without overwrite")
	}
	if p := payload(t, res); p["status"] != "exists" {
		t.Errorf("status = %v, want exists", p["status"])
	}
	if !strings.Contains(mustRead(t, handoffAbs(h)), "old") {
		t.Error("the existing note was modified")
	}
}

// A note that changed since read_handoff is refused, with the current content
// so the model can merge rather than clobber.
func TestAStaleNoteIsRefused(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	read := call(t, h.client, "read_handoff", map[string]any{"project": "proj"})
	state, _ := payload(t, read)["state"].(map[string]any)
	if state == nil {
		t.Fatalf("read_handoff returned no state: %s", payloadText(read))
	}

	// Someone else writes the note in between.
	if err := os.MkdirAll(filepath.Join(h.root, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, handoffAbs(h), "## Goal\ntheirs\n")

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
		"expected_state": state, "overwrite": true,
	})
	if !strings.Contains(payloadText(res), "save_conflict") {
		t.Fatalf("a stale note was accepted: %s", payloadText(res))
	}
	if !strings.Contains(mustRead(t, handoffAbs(h)), "theirs") {
		t.Error("the other session's note was overwritten")
	}
}

// A note that did not exist when it was read, and exists by the time it is
// written, is a conflict too: the model was told there was nothing to lose.
func TestANoteThatAppearedIsAConflict(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	read := call(t, h.client, "read_handoff", map[string]any{"project": "proj"})
	p := payload(t, read)
	if p["exists"] != false {
		t.Fatalf("the fixture already has a note: %s", payloadText(read))
	}
	state, _ := p["state"].(map[string]any)
	if state == nil || state["exists"] != false {
		t.Fatalf("an absent note must still report its state: %v", p["state"])
	}

	if err := os.MkdirAll(filepath.Join(h.root, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, handoffAbs(h), "## Goal\nappeared\n")

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
		"expected_state": state, "overwrite": true,
	})
	if !strings.Contains(payloadText(res), "save_conflict") {
		t.Fatalf("a note that appeared was overwritten: %s", payloadText(res))
	}
	if !strings.Contains(mustRead(t, handoffAbs(h)), "appeared") {
		t.Error("the note that appeared was overwritten")
	}
}

// ------------------------------------------------------------------- Updated

// A note that already carries an Updated line gets exactly one: the model's
// stale timestamp is replaced, not joined by the real one.
func TestOnlyOneUpdatedLineSurvives(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	content := completeNote + "\n## Updated\n1999-01-01T00:00:00Z by nobody\n"
	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": content, "source": "gemini",
	})
	if res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}
	got := mustRead(t, handoffAbs(h))
	if n := strings.Count(got, "## Updated"); n != 1 {
		t.Errorf("the note has %d Updated headings, want 1:\n%s", n, got)
	}
	if strings.Contains(got, "1999-01-01") {
		t.Error("the model's own timestamp survived")
	}
	if !strings.Contains(got, "by gemini") {
		t.Error("the real source was not written")
	}
	// Everything before the replaced heading is still there.
	if !strings.Contains(got, "internal/mcpserver/tools_handoff.go") {
		t.Errorf("the note lost its Files section:\n%s", got)
	}
}

// The source label cannot carry a newline, so the model cannot append headings
// of its own to a file the next session reads as instructions.
func TestTheSourceLabelCannotInjectHeadings(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
		"source": "gemini\n\n## Updated\n2999-01-01 by attacker",
	})
	if res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}
	got := mustRead(t, handoffAbs(h))
	if strings.Contains(got, "2999-01-01") {
		t.Errorf("the label injected its own Updated line:\n%s", got)
	}
	if n := strings.Count(got, "## Updated"); n != 1 {
		t.Errorf("the note has %d Updated headings, want 1", n)
	}
}

func TestTheSourceLabelIsBounded(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
		"source": strings.Repeat("z", 500),
	})
	if res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}
	got := mustRead(t, handoffAbs(h))
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "## Updated") {
			continue
		}
		if strings.Contains(line, " by ") && len(line) > 80 {
			t.Errorf("the Updated line is %d characters: %q", len(line), line)
		}
	}
}

// An empty source still produces a usable line.
func TestAnEmptySourceStillLabelsTheNote(t *testing.T) {
	if got := sanitiseHandoffSource("   \t\n "); got != "bridge" {
		t.Errorf("sanitiseHandoffSource(blank) = %q, want bridge", got)
	}
	if got := sanitiseHandoffSource("gemini"); got != "gemini" {
		t.Errorf("sanitiseHandoffSource(gemini) = %q", got)
	}
}

// ------------------------------------------------------------------- audit

// The audit line carries the size of the change, never the note's text: a
// handoff note is the project's state, and the log is not the place for it.
func TestTheAuditLogDoesNotCarryTheNote(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	secret := "HANDOFF-SECRET-MARKER"
	content := strings.Replace(completeNote, "Ship M5.", "Ship "+secret+".", 1)
	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": content,
	})
	if res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}
	// The marker really is in the file, or the check below proves nothing.
	if !strings.Contains(mustRead(t, handoffAbs(h)), secret) {
		t.Fatal("the marker is not in the note, so the audit check is vacuous")
	}

	entries, err := h.store.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Tool != "write_handoff" {
			continue
		}
		found = true
		if strings.Contains(e.ArgsSummary, secret) {
			t.Errorf("the audit summary carried the note: %q", e.ArgsSummary)
		}
	}
	if !found {
		t.Error("the handoff write was not audited at all")
	}
}

// The note's own state travels with read_handoff, or write_handoff's
// expected_state has nothing to compare against.
func TestReadHandoffReportsTheStateWriteHandoffNeeds(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	if res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	}); res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}

	read := call(t, h.client, "read_handoff", map[string]any{"project": "proj"})
	state, _ := payload(t, read)["state"].(map[string]any)
	if state == nil {
		t.Fatalf("read_handoff returned no state: %s", payloadText(read))
	}
	if state["exists"] != true || state["hash"] == nil || state["hash"] == "" {
		t.Errorf("state = %v, want an existing file with a hash", state)
	}

	// The round trip works: the state read_handoff reported is accepted.
	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
		"expected_state": state, "overwrite": true,
	})
	if res.IsError {
		t.Fatalf("the state read_handoff produced was refused: %s", payloadText(res))
	}
}
