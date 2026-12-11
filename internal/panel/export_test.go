package panel

import (
	"context"
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/arisvia/cyrene-bridge/internal/store"
)

// writeAudit inserts one audit row with the given summary.
func writeAudit(t *testing.T, h *panelHarness, summary, tool, outcome string) {
	t.Helper()
	if err := h.store.Audit(context.Background(), store.AuditEntry{
		ConnectionID: "conn1", WorkspaceID: "proj", Tool: tool,
		PermissionKey: store.PermWrite, ArgsSummary: summary, Outcome: outcome,
	}); err != nil {
		t.Fatal(err)
	}
}

// readCSV parses an export response body.
func readCSV(t *testing.T, body string) [][]string {
	t.Helper()
	rows, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatalf("the export is not valid CSV: %v\n%s", err, body)
	}
	return rows
}

// ------------------------------------------------------------------- basics

// The export's header and its columns must line up by name. A row joined into
// one string and searched for substrings cannot tell two columns apart: the
// correctness review swapped connection_id and workspace_id and every test
// stayed green, because both values were simply "somewhere in the row".
func TestTheExportReturnsCSV(t *testing.T) {
	h := newPanelHarness(t)
	writeAudit(t, h, "path=README.md", "read_file", "executed")

	status, header, body := h.getResponse(t, "/api/audit/export")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", status, body)
	}
	if ct := header.Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Errorf("Content-Type = %q, want text/csv", ct)
	}
	if cd := header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") ||
		!strings.Contains(cd, ".csv") {
		t.Errorf("Content-Disposition = %q, want a CSV attachment", cd)
	}
	if cc := header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}

	rows := readCSV(t, body)
	if len(rows) != 2 {
		t.Fatalf("%d rows, want a header and one record:\n%s", len(rows), body)
	}
	if len(rows[0]) != len(exportColumns) {
		t.Fatalf("the header has %d columns, want %d", len(rows[0]), len(exportColumns))
	}
	// Each cell is looked up by its column name, so a column that moves or
	// swaps fails here rather than passing as "the value is somewhere".
	cell := func(name string) string {
		i := indexOfColumn(t, name)
		if i >= len(rows[1]) {
			t.Fatalf("the record has %d cells, so column %q is missing", len(rows[1]), name)
		}
		return rows[1][i]
	}
	for i, name := range exportColumns {
		if rows[0][i] != name {
			t.Errorf("header column %d = %q, want %q", i, rows[0][i], name)
		}
	}
	if got := cell("tool"); got != "read_file" {
		t.Errorf("tool = %q, want read_file", got)
	}
	if got := cell("args_summary"); !strings.Contains(got, "path=README.md") {
		t.Errorf("args_summary = %q, want the summary", got)
	}
	if got := cell("outcome"); got != "executed" {
		t.Errorf("outcome = %q, want executed", got)
	}
	if got := cell("connection_id"); got != "conn1" {
		t.Errorf("connection_id = %q, want conn1", got)
	}
	if got := cell("workspace_id"); got != "proj" {
		t.Errorf("workspace_id = %q, want proj", got)
	}
	if got := cell("permission_key"); got != "write" {
		t.Errorf("permission_key = %q, want write", got)
	}
}

// indexOfColumn returns a column's position, failing when the name is not in
// the header at all.
func indexOfColumn(t *testing.T, name string) int {
	t.Helper()
	for i, c := range exportColumns {
		if c == name {
			return i
		}
	}
	t.Fatalf("column %q is not in the header %v", name, exportColumns)
	return -1
}

// The export shares the on-screen log's filters, so what is exported is what
// the owner was looking at.
func TestTheExportHonoursTheFilters(t *testing.T) {
	h := newPanelHarness(t)
	writeAudit(t, h, "path=a.txt", "read_file", "executed")
	writeAudit(t, h, "path=b.txt", "write_file", "pending")

	status, _, body := h.getResponse(t, "/api/audit/export?tool=write_file")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	rows := readCSV(t, body)
	if len(rows) != 2 {
		t.Fatalf("%d rows, want a header and one record:\n%s", len(rows), body)
	}
	if !strings.Contains(strings.Join(rows[1], ","), "write_file") {
		t.Errorf("the filter was not applied: %v", rows[1])
	}
}

// A filter value that is too long is refused rather than truncated, so the
// owner is not handed a file that quietly answered a different question.
func TestAnOversizedFilterIsRefused(t *testing.T) {
	h := newPanelHarness(t)
	long := strings.Repeat("x", maxFilterValue+1)
	if status, _, _ := h.getResponse(t, "/api/audit/export?tool="+long); status != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", status)
	}
}

// ------------------------------------------------------- formula injection

// A cell that starts with =, +, - or @ is a formula to a spreadsheet. The log
// holds values the model chose, so a workspace or a summary can be one. The
// exported file must not evaluate when it is opened.
func TestAFormulaCellIsNeutralised(t *testing.T) {
	for _, formula := range []string{
		"=cmd|'/c calc'!A1",
		"+1+1",
		"-2+3",
		"@SUM(A1:A2)",
		"=HYPERLINK(\"http://evil\",\"click\")",
	} {
		t.Run(formula, func(t *testing.T) {
			got := csvCell(formula)
			// The prefix must not be whitespace: a reader that trims leading
			// whitespace before evaluating would strip it and run the formula.
			if !strings.HasPrefix(got, "'") {
				t.Errorf("csvCell(%q) = %q, want a leading quote", formula, got)
			}
			// And under both readings — with the prefix stripped and without —
			// the cell must not start with a formula character.
			for _, seen := range []string{got, strings.TrimLeft(got, " \t\r\n\v\f")} {
				if seen == "" {
					continue
				}
				switch seen[0] {
				case '=', '+', '-', '@':
					t.Errorf("csvCell(%q) = %q, which a spreadsheet reads as a formula", formula, got)
				}
			}
		})
	}
}

// Leading whitespace is trimmed by a spreadsheet before it decides whether a
// cell is a formula, so a tab or a newline in front of "=" needs the same
// treatment.
func TestAFormulaBehindWhitespaceIsNeutralised(t *testing.T) {
	// A spreadsheet trims leading whitespace before deciding whether a cell is
	// a formula, so every kind of leading whitespace is a way in — not only
	// the tab, the carriage return and the newline.
	for _, in := range []string{
		"\t=1+1", "\r=1+1", "\n=1+1", "  =1+1", " \t =1+1", "\v=1+1", "\f=1+1",
		"  +1+1", "  -2+3", "  @SUM(A1)",
	} {
		got := csvCell(in)
		if !strings.HasPrefix(got, "'") {
			t.Errorf("csvCell(%q) = %q, want a leading quote", in, got)
		}
		for _, seen := range []string{got, strings.TrimLeft(got, " \t\r\n\v\f")} {
			if seen == "" {
				continue
			}
			switch seen[0] {
			case '=', '+', '-', '@':
				t.Errorf("csvCell(%q) = %q, which a spreadsheet reads as a formula", in, got)
			}
		}
	}
}

// An ordinary value is left alone: a tab in front of everything would make the
// file unpleasant to read for no reason.
func TestAnOrdinaryCellIsUnchanged(t *testing.T) {
	for _, in := range []string{"path=README.md", "executed", "read_file", "0", "a,b", "héllo"} {
		if got := csvCell(in); got != in {
			t.Errorf("csvCell(%q) = %q, want it unchanged", in, got)
		}
	}
}

// The neutralisation reaches the file, not only the helper: the values are
// written from the store, which holds them raw.
func TestTheExportedFileCarriesNoFormula(t *testing.T) {
	h := newPanelHarness(t)
	formula := "=cmd|'/c calc'!A1"
	writeAudit(t, h, formula, "read_file", "executed")
	writeAudit(t, h, "path=ok.txt", "write_file", "executed")

	_, _, body := h.getResponse(t, "/api/audit/export")
	rows := readCSV(t, body)
	if len(rows) != 3 {
		t.Fatalf("%d rows, want a header and two records", len(rows))
	}
	// Every cell of every row is read as a spreadsheet would: after the CSV
	// parser has unquoted it, the first character must not start a formula.
	for i, row := range rows[1:] {
		for j, cell := range row {
			if cell == "" {
				continue
			}
			switch cell[0] {
			case '=', '+', '-', '@':
				t.Errorf("row %d column %d starts a formula: %q", i+1, j, cell)
			}
		}
	}
	// And the value is still there, so the log is not made useless.
	if !strings.Contains(body, "calc") {
		t.Errorf("the neutralised value was dropped rather than escaped:\n%s", body)
	}
}

// A value containing a comma, a quote or a newline stays one cell: the CSV
// writer quotes it, and the parser reads back the original.
func TestAWertWithSeparatorsStaysOneCell(t *testing.T) {
	h := newPanelHarness(t)
	tricky := `path=a,b.txt note="quoted" multi` + "\nline"
	writeAudit(t, h, tricky, "write_file", "executed")

	_, _, body := h.getResponse(t, "/api/audit/export")
	rows := readCSV(t, body)
	if len(rows) != 2 {
		t.Fatalf("%d rows, want a header and one record:\n%s", len(rows), body)
	}
	if len(rows[1]) != len(exportColumns) {
		t.Fatalf("the record has %d cells, want %d: %v", len(rows[1]), len(exportColumns), rows[1])
	}
	if got := rows[1][indexOfColumn(t, "args_summary")]; got != tricky {
		t.Errorf("the summary round-tripped as %q, want %q", got, tricky)
	}
}

// ------------------------------------------------------------------- bounds

// One export is bounded, so a long-lived bridge cannot be made to materialise
// its whole log in one response.
//
// The panel's ceiling is deliberately below the store's, so this test can tell
// which layer limited the result: with both at the same number, a query
// clamped by the store would satisfy an assertion about the panel's bound.
func TestTheExportIsBounded(t *testing.T) {
	h := newPanelHarness(t)
	// More rows than either ceiling, so both are reachable.
	for i := range store.MaxAuditLimit + 25 {
		writeAudit(t, h, "path=f"+strconv.Itoa(i)+".txt", "read_file", "executed")
	}
	status, header, body := h.getResponse(t, "/api/audit/export")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	rows := readCSV(t, body)
	if len(rows)-1 != maxExportRows {
		t.Errorf("the export returned %d records, want the panel's ceiling of %d",
			len(rows)-1, maxExportRows)
	}
	// The extra row was asked for and dropped, which is what distinguishes
	// "there is more" from "there is exactly this much".
	if header.Get("X-Cyrene-Bridge-Truncated") != "true" {
		t.Error("a truncated export does not say it was truncated")
	}
}

// An export that returns everything says nothing about truncation, so the
// header is not set for a complete one — including the boundary where the log
// holds exactly as many rows as the export returns.
//
// That boundary is the whole point: with exactly maxExportRows rows the query
// cannot say whether a further row exists, and marking it truncated would tell
// the owner to go looking for records that are not there.
func TestACompleteExportIsNotMarkedTruncated(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows int
	}{
		{"a few rows", 10},
		{"one below the ceiling", maxExportRows - 1},
		{"exactly the ceiling", maxExportRows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPanelHarness(t)
			for i := range tc.rows {
				writeAudit(t, h, "path=f"+strconv.Itoa(i)+".txt", "read_file", "executed")
			}
			_, header, body := h.getResponse(t, "/api/audit/export")
			if got := header.Get("X-Cyrene-Bridge-Truncated"); got != "" {
				t.Errorf("X-Cyrene-Bridge-Truncated = %q, want it absent", got)
			}
			rows := readCSV(t, body)
			if len(rows)-1 != tc.rows {
				t.Errorf("the export returned %d records, want all %d", len(rows)-1, tc.rows)
			}
		})
	}
}

// A cell past the ceiling is cut, so a value from a future column cannot make
// one row enormous.
func TestAnOversizedCellIsCut(t *testing.T) {
	huge := strings.Repeat("x", maxExportCellBytes*2)
	got := csvCell(huge)
	if len(got) > maxExportCellBytes {
		t.Errorf("csvCell returned %d bytes for a %d ceiling", len(got), maxExportCellBytes)
	}
}

// ------------------------------------------------------------------ session

// The export is behind the same session as the log: it carries every call the
// model made, which is exactly what a panel that was not authenticated would
// leak.
func TestTheExportRequiresASession(t *testing.T) {
	h := newPanelHarness(t)
	if status := h.getWithoutSession(t, "/api/audit/export"); status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", status)
	}
}

// A request that came through the tunnel is public, whatever its session.
func TestTheExportRefusesAProxiedRequest(t *testing.T) {
	h := newPanelHarness(t)
	if status := h.getProxied(t, "/api/audit/export"); status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", status)
	}
}

// An empty log exports a header and nothing else, rather than an error.
func TestAnEmptyLogExportsAHeaderOnly(t *testing.T) {
	h := newPanelHarness(t)
	status, _, body := h.getResponse(t, "/api/audit/export")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	rows := readCSV(t, body)
	if len(rows) != 1 {
		t.Errorf("%d rows, want just the header", len(rows))
	}
}

// The reader the export writes to is the response, so the row count is what
// the client receives; a truncated body would be a short file presented as a
// complete one.
func TestTheExportIsFlushed(t *testing.T) {
	h := newPanelHarness(t)
	for i := range 50 {
		writeAudit(t, h, "path=f"+string(rune('a'+i%26))+".txt", "read_file", "executed")
	}
	_, _, body := h.getResponse(t, "/api/audit/export")
	rows := readCSV(t, body)
	if len(rows) != 51 {
		t.Errorf("%d rows, want 51", len(rows))
	}
	if !strings.HasSuffix(body, "\n") {
		t.Error("the export does not end with a newline, so the last row may be incomplete")
	}
}

// Every cell of a row goes through the formula guard, including the two
// numbers.
//
// Nothing writes a negative duration or exit code today, so the path is
// unreachable through the endpoint — but a column that skips the guard is a
// column a later change can quietly bypass it through, and "-5" starts with a
// character a spreadsheet reads as a formula. The row builder is therefore
// tested directly, where a negative value can be supplied.
func TestTheNumericColumnsAreGuardedToo(t *testing.T) {
	negative := -5
	row := auditRow(store.AuditEntry{
		At: 1, ConnectionID: "conn1", WorkspaceID: "proj", Tool: "run_command",
		PermissionKey: "command", ArgsSummary: "command=x", Outcome: "executed",
		DurationMS: int64(negative), ExitCode: &negative,
	})
	if len(row) != len(exportColumns) {
		t.Fatalf("the row has %d cells, want %d", len(row), len(exportColumns))
	}
	for _, name := range []string{"duration_ms", "exit_code"} {
		i := indexOfColumn(t, name)
		cell := row[i]
		if cell == "" {
			continue
		}
		switch cell[0] {
		case '=', '+', '-', '@':
			t.Errorf("%s = %q starts with a formula character", name, cell)
		}
	}
}
