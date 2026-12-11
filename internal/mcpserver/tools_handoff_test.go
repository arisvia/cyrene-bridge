package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

// A note that passes the section check must still have its six sections after
// rendering, wherever the model put its own "## Updated".
//
// The first version kept everything *before* the heading and dropped
// everything after it, which reads as right and destroys the note: Updated is
// not one of the six required sections, so a note that leads with it passes
// the check and is then written as a file containing nothing but the Updated
// line, reported as written. Measured: 123 bytes in, 47 bytes out.
func TestEveryAcceptedNoteKeepsItsSections(t *testing.T) {
	base := completeNote
	for _, tc := range []struct {
		name string
		note string
	}{
		{"updated first", "## Updated\n2020-01-01 by nobody\n\n" + base},
		{"updated in the middle", "## Goal\nShip M5.\n\n## Updated\n2020-01-01 by nobody\n\n" +
			"## Done\n- the handoff tools\n\n## Next\n- the review\n\n## Blockers\nnone\n\n" +
			"## Verify\ngo test ./...\n\n## Files\n- f.go\n"},
		{"updated last", base + "\n## Updated\n2020-01-01 by nobody\n"},
		{"updated lowercase", base + "\n## updated\n2020-01-01 by nobody\n"},
		{"two updated sections", "## Updated\na\n\n" + base + "\n## Updated\nb\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The note passes the check, or the case is about something else.
			if missing := missingHandoffSections(tc.note); len(missing) != 0 {
				t.Fatalf("the fixture does not pass the section check: %v", missing)
			}
			got := renderHandoff(tc.note, "gemini")
			for _, h := range handoffSections {
				if !strings.Contains(got, "## "+h) {
					t.Errorf("the rendered note lost ## %s:\n%s", h, got)
				}
			}
			if n := strings.Count(got, "## Updated"); n != 1 {
				t.Errorf("the rendered note has %d Updated headings, want 1:\n%s", n, got)
			}
			if strings.Contains(got, "2020-01-01") {
				t.Errorf("the model's own timestamp survived:\n%s", got)
			}
			if !strings.Contains(got, "by gemini") {
				t.Errorf("the real source was not written:\n%s", got)
			}
		})
	}
}

// The whole note, end to end: a note leading with Updated must reach disk with
// its sections, not only survive the pure function.
func TestANoteLeadingWithUpdatedIsWrittenWhole(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj",
		"content": "## Updated\n2020-01-01 by nobody\n\n" + completeNote,
		"source":  "gemini",
	})
	if res.IsError {
		t.Fatalf("the note was refused: %s", payloadText(res))
	}
	got := mustRead(t, handoffAbs(h))
	for _, h := range handoffSections {
		if !strings.Contains(got, "## "+h) {
			t.Errorf("the note on disk lost ## %s:\n%s", h, got)
		}
	}
	if !strings.Contains(got, "Ship M5") {
		t.Errorf("the note on disk lost its content:\n%s", got)
	}
}

// A code fence is closed by the same character and a run at least as long as
// the one that opened it. A single boolean that flips on any ``` or ~~~ lets a
// line of the other character "close" a fence it never opened, after which a
// heading inside the block reads as a real section.
func TestAFenceIsOnlyClosedByItsOwnMarker(t *testing.T) {
	head := "## Goal\nx\n\n## Done\nx\n\n## Next\nx\n\n## Blockers\nx\n\n## Verify\nx\n"
	for _, tc := range []struct {
		name string
		body string
	}{
		{"tilde inside a backtick fence", head + "```\n~~~\n## Files\nx\n```\n"},
		{"backtick inside a tilde fence", head + "~~~\n```\n## Files\nx\n~~~\n"},
		{"shorter run inside a longer fence", head + "````\n```\n## Files\nx\n````\n"},
		{"a tilde fence", head + "~~~\n## Files\nx\n~~~\n"},
		{"a backtick fence", head + "```\n## Files\nx\n```\n"},
		{"a fence that is never closed", head + "```\n## Files\nx\n"},
		{"a longer run closes a shorter fence", head + "```\n## Files\nx\n````\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missing := missingHandoffSections(tc.body)
			if len(missing) != 1 || missing[0] != "Files" {
				t.Errorf("missing = %v, want [Files]: the only Files heading is inside the fence", missing)
			}
		})
	}
}

// A fence does close on its own marker, so a note that legitimately documents
// a fence in one section still has its real sections recognised.
func TestAFenceStillEndsAtItsOwnMarker(t *testing.T) {
	note := "## Goal\nx\n\n```\n## Done\nthis one is code\n```\n\n## Done\nreal\n\n" +
		"## Next\nx\n\n## Blockers\nx\n\n## Verify\nx\n\n## Files\nx\n"
	if missing := missingHandoffSections(note); len(missing) != 0 {
		t.Errorf("missing = %v, want none: the real ## Done is outside the fence", missing)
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

// The label is cut to 24 bytes.
//
// The bound is written as a literal, not derived from handoffSourceMax: a test
// that computes its expectation from the constant passes however the constant
// is changed, which is how a cap of 48 and a cap of 51 both went unnoticed.
//
// 24 is the documented cap (docs/HANDOFF.md: the Updated line is a timestamp
// and a short label, never free text from the conversation).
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

	lines := strings.Split(mustRead(t, handoffAbs(h)), "\n")
	idx := -1
	for i, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), "## Updated") {
			idx = i
			break
		}
	}
	if idx < 0 || idx+1 >= len(lines) {
		t.Fatalf("the note has no Updated line:\n%s", mustRead(t, handoffAbs(h)))
	}
	stamp := lines[idx+1]
	const wantCap = 24
	maxLen := len(time.RFC3339) + len(" by ") + wantCap
	if len(stamp) > maxLen {
		t.Errorf("the Updated line is %d bytes, past the %d a 24-byte label allows: %q",
			len(stamp), maxLen, stamp)
	}
	// And the label really is the one that was written, so the bound did not
	// come from an empty label.
	if !strings.Contains(stamp, " by z") {
		t.Errorf("the label was dropped rather than bounded: %q", stamp)
	}
}

// A label cut on a character boundary stays valid UTF-8. A note containing
// invalid bytes is treated as binary by the next read_handoff, which would
// make the bridge's own handoff unreadable.
func TestTheLabelIsCutOnACharacterBoundary(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	// Three-byte characters straddling the 24-byte cut.
	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
		"source": strings.Repeat("中", 40),
	})
	if res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}
	body := mustRead(t, handoffAbs(h))
	if !utf8.ValidString(body) {
		t.Error("the note contains invalid UTF-8: the label was cut mid-character")
	}
	// And it is still readable, which is the property that matters.
	read := call(t, h.client, "read_handoff", map[string]any{"project": "proj"})
	if p := payload(t, read); p["exists"] != true {
		t.Errorf("the note the bridge wrote is not readable: %s", payloadText(read))
	}
}

// A line separator that is not CR or LF must not survive into the label, or it
// can start a line of its own in a file the next session reads as instructions.
//
// The check is on the separator character itself rather than on the text after
// it: the earlier version looked for "2999", which the truncation to 24 bytes
// removed on its own, so the test passed whether or not the separator was
// stripped.
func TestTheLabelDropsUnicodeLineSeparators(t *testing.T) {
	for _, sep := range []string{"\u0085", "\u2028", "\u2029"} {
		got := sanitiseHandoffSource("gemini" + sep + "more text here")
		if strings.ContainsRune(got, []rune(sep)[0]) {
			t.Errorf("sanitiseHandoffSource kept %q: %q", sep, got)
		}
		if got != "gemini" {
			t.Errorf("sanitiseHandoffSource(%q) = %q, want just the part before the separator",
				"gemini"+sep+"more text here", got)
		}
	}
	// Invisible characters have no place in a label either.
	for _, c := range []string{"\u200b", "\u200e", "\u202e", "\ufeff"} {
		got := sanitiseHandoffSource("gem" + c + "ini")
		if strings.ContainsRune(got, []rune(c)[0]) {
			t.Errorf("sanitiseHandoffSource kept the invisible character %q: %q", c, got)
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
		// The outcome matters as much as the summary: a write that happened
		// recorded as "pending" is a log that lies about what the bridge did.
		if e.Outcome != "executed" {
			t.Errorf("a completed write was audited as %q, want executed", e.Outcome)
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

// A note created by someone else while the card was waiting must not be
// replaced without overwrite — on the **execution** path, after approval.
//
// The correctness review found the handler's check had a test and this one did
// not: the two are separate code, so removing this check left the suite green.
func TestTheExecutionPathAlsoHonoursOverwrite(t *testing.T) {
	h, _ := newHandoffHarness(t)

	// No note exists yet, so the request is created without overwrite.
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

	// Another session writes the note before the model collects the result.
	if err := os.MkdirAll(filepath.Join(h.root, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, handoffAbs(h), "## Goal\ntheirs\n")

	st := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	text := payloadText(st)
	// The file is what matters: a note written by another session while the
	// card was waiting must still be there.
	if got := mustRead(t, handoffAbs(h)); !strings.Contains(got, "theirs") {
		t.Fatalf("the execution path replaced a note without overwrite: %q", got)
	}
	// And the answer has to say why, or the model retries the same call. The
	// result travels through the failed-approval envelope, so the reason is in
	// the stored failure text rather than as a top-level status.
	if !strings.Contains(text, "overwrite") {
		t.Errorf("the refusal does not explain that overwrite was needed: %s", text)
	}
	if strings.Contains(text, "Ship M5") {
		t.Errorf("the refused write's content leaked into the answer: %s", text)
	}
}

// A refused write leaves an audit row, like every other call: a refusal with no
// row is a call the log cannot account for.
func TestARefusedWriteIsAudited(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	if err := os.MkdirAll(filepath.Join(h.root, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, handoffAbs(h), "## Goal\ntheirs\n")

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	})
	if p := payload(t, res); p["status"] != "exists" {
		t.Fatalf("status = %v, want exists", p["status"])
	}

	entries, err := h.store.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Tool == "write_handoff" && e.Outcome == "rejected" {
			found = true
		}
	}
	if !found {
		t.Error("a refused handoff write left no audit row")
	}
}

// A refused card must not leave an empty .agents behind: workspace_status
// reports the directory's presence as agent rules, so the model would look for
// a handoff note that is not there.
func TestARefusedWriteLeavesNoEmptyDirectory(t *testing.T) {
	h, _ := newHandoffHarness(t)
	// write is ask, so the call is refused by the owner rather than denied.
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalDeny, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}
	call(t, h.client, "approval_status", map[string]any{"request_id": id})

	if entries, err := os.ReadDir(filepath.Join(h.root, ".agents")); err == nil {
		t.Errorf("a refused handoff left .agents behind with %d entries", len(entries))
	} else if !os.IsNotExist(err) {
		t.Fatalf("reading .agents: %v", err)
	}
}

// An approved write still creates the directory, so removing it at plan time
// does not break the write itself.
func TestAnApprovedWriteStillCreatesTheDirectory(t *testing.T) {
	h, _ := newHandoffHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_handoff", map[string]any{
		"project": "proj", "content": completeNote,
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}
	call(t, h.client, "approval_status", map[string]any{"request_id": id})

	if _, err := os.Stat(handoffAbs(h)); err != nil {
		t.Errorf("the approved note was not written: %v", err)
	}
}
