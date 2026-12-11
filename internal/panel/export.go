package panel

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
)

// The audit export writes the activity log as CSV, so the owner can keep a
// record outside the bridge or read it in a spreadsheet.
//
// Two things make a CSV export of a log more dangerous than it looks, and both
// are handled here rather than by the caller:
//
//   - A cell that starts with =, +, - or @ is a formula to a spreadsheet. The
//     audit log holds values the model chose — a workspace name, a path, a
//     summary — so a workspace called "=cmd|'/c calc'!A1" would run when the
//     exported file is opened. Quoting the cell is not enough: the formula is
//     still evaluated inside the quotes. The value is therefore prefixed with a
//     tab, which a spreadsheet reads as text.
//   - The export is bounded. A log that grows without limit would let one
//     request pull every record ever written into memory and into a response.

const (
	// maxExportRows bounds one export. The audit log is kept for 30 days, so a
	// busy bridge can have more rows than this; a truncated export says so in
	// a response header rather than handing back a file that looks complete.
	maxExportRows = 5000
	// maxExportCellBytes bounds one cell. Every value is already bounded at
	// the point it is written — the summary by maxAuditSummary, the ids by the
	// schema — so this only catches a value from a future column.
	maxExportCellBytes = 4096
)

// exportColumns is the header row, and the order the fields are written in.
var exportColumns = []string{
	"time", "connection_id", "workspace_id", "tool", "permission_key", "risk",
	"args_summary", "outcome", "approval_id", "duration_ms", "exit_code",
}

// handleAuditExport serves the filtered audit log as a CSV download.
//
// It shares the filters with the on-screen log, so what the owner exports is
// what they were looking at.
func (p *Server) handleAuditExport(w http.ResponseWriter, r *http.Request) {
	f, ok := p.auditFilter(w, r, maxExportRows)
	if !ok {
		return
	}
	// One row more than the export returns, so "there was more" is known rather
	// than guessed. With exactly maxExportRows rows a query cannot say whether
	// a 5001st exists, and marking that export truncated would tell the owner
	// to go looking for records that are not there.
	f.Limit = maxExportRows + 1
	entries, err := p.store.ListAuditFiltered(r.Context(), f)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "audit log unreadable")
		return
	}
	truncated := len(entries) > maxExportRows
	if truncated {
		entries = entries[:maxExportRows]
	}

	// The headers are set before the first write, because a failure partway
	// through the body cannot change the status code any more.
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="cyrene-bridge-audit-%s.csv"`, time.Now().Format("20060102-150405")))
	// A download is not a page the browser should cache: the log changes, and
	// a cached copy would be a stale record presented as the current one.
	w.Header().Set("Cache-Control", "no-store")
	// The entries are already in hand, so whether the export is complete is
	// known before the first byte is written. A bounded export that does not
	// say it was bounded is a short record presented as the whole one.
	if truncated {
		w.Header().Set("X-Cyrene-Bridge-Truncated", "true")
	}

	cw := csv.NewWriter(w)
	_ = cw.Write(exportColumns)
	for _, e := range entries {
		_ = cw.Write(auditRow(e))
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		// The status and headers are already sent, so the only thing left is to
		// say so in the body; the client's file will be short, which is better
		// than a file that silently stops mid-row.
		fmt.Fprintf(w, "\n# the export ended early: %v\n", err)
	}
}

// auditRow turns one entry into the cells of one row, in exportColumns order.
//
// Every cell goes through csvCell. The store does not sanitise what it holds —
// a workspace name, a path and a summary are whatever the model or the owner
// wrote — so the only place a formula can be stopped is here, at the point the
// value becomes a cell.
func auditRow(e store.AuditEntry) []string {
	exit := ""
	if e.ExitCode != nil {
		exit = strconv.Itoa(*e.ExitCode)
	}
	return []string{
		// The timestamp is formatted here, so it always starts with a digit.
		time.Unix(e.At, 0).UTC().Format(time.RFC3339),
		csvCell(e.ConnectionID),
		csvCell(e.WorkspaceID),
		csvCell(e.Tool),
		csvCell(e.PermissionKey),
		csvCell(e.Risk),
		csvCell(e.ArgsSummary),
		csvCell(e.Outcome),
		csvCell(e.ApprovalID),
		// The two numbers go through csvCell too. A negative duration or exit
		// code formats to a string starting with "-", which is one of the
		// characters a spreadsheet reads as a formula. Nothing writes a negative
		// value today, so the path is unreachable — but a column that skips the
		// guard is a column a later change can quietly bypass it through.
		csvCell(strconv.FormatInt(e.DurationMS, 10)),
		csvCell(exit),
	}
}

// csvCell makes one value safe to write into a spreadsheet.
//
// A cell whose first non-space character is =, +, - or @ is a formula to a
// spreadsheet. The log holds values the model chose — a workspace name, a path,
// a summary — so one of them can be a formula, and opening the exported file
// would evaluate it.
//
// The check is against the first non-space character, not the first byte:
// Excel and LibreOffice trim leading whitespace before deciding whether a cell
// is a formula, so "  =1+1" runs just as "=1+1" does.
//
// The prefix is a single quote rather than a tab. A tab is whitespace, so a
// reader that trims leading whitespace before evaluating would strip it and
// run the formula anyway; a quote is not whitespace, so it survives both
// readings. Quoting the field alone does not help — the formula is evaluated
// inside the quotes — and the quote is inside the field, so the CSV stays well
// formed.
//
// The cost is that the exported file shows the quote. That is the right trade
// for a log: a visible character is better than a command that runs when the
// owner opens the file.
func csvCell(s string) string {
	if len(s) > maxExportCellBytes {
		// On a character boundary: a cell cut mid-character is invalid UTF-8,
		// which a spreadsheet shows as mojibake.
		s = util.TruncateUTF8(s, maxExportCellBytes)
	}
	if s == "" {
		return s
	}
	trimmed := strings.TrimLeft(s, " \t\r\n\v\f")
	if trimmed == "" {
		return s
	}
	switch trimmed[0] {
	case '=', '+', '-', '@':
		return "'" + s
	}
	return s
}

// auditFilter reads the shared filter from the query string. It writes the
// error response itself and reports false when the filter is unusable.
func (p *Server) auditFilter(w http.ResponseWriter, r *http.Request, limit int) (store.AuditFilter, bool) {
	q := r.URL.Query()
	f := store.AuditFilter{
		ConnectionID:  strings.TrimSpace(q.Get("connection_id")),
		WorkspaceID:   strings.TrimSpace(q.Get("workspace_id")),
		Tool:          strings.TrimSpace(q.Get("tool")),
		PermissionKey: strings.TrimSpace(q.Get("permission")),
		Outcome:       strings.TrimSpace(q.Get("outcome")),
		Limit:         limit,
	}
	// A filter value is a caller-supplied string, so each one is bounded the
	// same way an audit summary is.
	for _, v := range []*string{&f.ConnectionID, &f.WorkspaceID, &f.Tool, &f.PermissionKey, &f.Outcome} {
		if len(*v) > maxFilterValue {
			fail(w, http.StatusBadRequest, "bad_filter", "a filter value is too long")
			return f, false
		}
	}
	if s := strings.TrimSpace(q.Get("since")); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		// A value that does not parse is refused rather than dropped. Ignoring
		// it returns the whole unfiltered log to a caller who asked for a
		// slice, which is a different answer than the one they asked for.
		if err != nil || n <= 0 {
			fail(w, http.StatusBadRequest, "bad_filter", "since must be a positive unix timestamp")
			return f, false
		}
		f.Since = n
	}
	return f, true
}
