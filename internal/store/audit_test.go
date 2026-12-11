package store

import (
	"context"
	"path/filepath"
	"testing"
)

func newAuditStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestListAuditFiltered(t *testing.T) {
	s := newAuditStore(t)
	ctx := context.Background()
	rows := []AuditEntry{
		{ConnectionID: "c1", WorkspaceID: "w1", Tool: "read_file", PermissionKey: PermRead, Outcome: "executed", ArgsSummary: "path=a"},
		{ConnectionID: "c1", WorkspaceID: "w1", Tool: "write_file", PermissionKey: PermWrite, Outcome: "denied", ArgsSummary: "path=b"},
		{ConnectionID: "c2", WorkspaceID: "w2", Tool: "write_file", PermissionKey: PermWrite, Outcome: "executed", ArgsSummary: "path=c"},
		{ConnectionID: "c2", WorkspaceID: "w2", Tool: "delete_file", PermissionKey: PermDelete, Outcome: "pending", ArgsSummary: "path=d"},
	}
	for _, r := range rows {
		if err := s.Audit(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name   string
		filter AuditFilter
		want   int
	}{
		{"no filter", AuditFilter{}, 4},
		{"by tool", AuditFilter{Tool: "write_file"}, 2},
		{"by permission", AuditFilter{PermissionKey: PermWrite}, 2},
		{"by outcome", AuditFilter{Outcome: "denied"}, 1},
		{"by connection", AuditFilter{ConnectionID: "c2"}, 2},
		{"by workspace", AuditFilter{WorkspaceID: "w1"}, 2},
		{"combined", AuditFilter{Tool: "write_file", Outcome: "executed"}, 1},
		{"no match", AuditFilter{Tool: "git_exec"}, 0},
	}
	for _, tc := range cases {
		got, err := s.ListAuditFiltered(ctx, tc.filter)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if len(got) != tc.want {
			t.Errorf("%s: got %d rows, want %d", tc.name, len(got), tc.want)
		}
	}
}

// A filter value is bound as a parameter, so it can never reach the SQL as
// anything but a value.
func TestListAuditFilteredTreatsValuesAsValues(t *testing.T) {
	s := newAuditStore(t)
	ctx := context.Background()
	if err := s.Audit(ctx, AuditEntry{
		ConnectionID: "c1", Tool: "read_file", PermissionKey: PermRead,
		Outcome: "executed", ArgsSummary: "path=a",
	}); err != nil {
		t.Fatal(err)
	}
	// A value that would end the query and start another, if it were
	// interpolated.
	got, err := s.ListAuditFiltered(ctx, AuditFilter{Tool: "x'; DROP TABLE audit; --"})
	if err != nil {
		t.Fatalf("a filter value with SQL in it returned an error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d rows, want 0", len(got))
	}
	// The table is still there.
	all, err := s.ListAudit(ctx, 10)
	if err != nil {
		t.Fatalf("the audit table did not survive: %v", err)
	}
	if len(all) != 1 {
		t.Errorf("got %d rows after the injection attempt, want 1", len(all))
	}
}

func TestListAuditFilteredLimitIsBounded(t *testing.T) {
	s := newAuditStore(t)
	ctx := context.Background()
	// More rows than the ceiling, so the clamp is observable. With fewer rows
	// than the limit asked for, a query returns all of them whether or not the
	// limit was clamped, and the test would pass with no bound at all.
	for i := range MaxAuditLimit + 25 {
		if err := s.Audit(ctx, AuditEntry{
			Tool: "read_file", Outcome: "executed", ArgsSummary: "x",
		}); err != nil {
			t.Fatal(i, err)
		}
	}
	// A limit past the ceiling is clamped rather than honoured.
	got, err := s.ListAuditFiltered(ctx, AuditFilter{Limit: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != MaxAuditLimit {
		t.Errorf("got %d rows, want the ceiling of %d", len(got), MaxAuditLimit)
	}
	small, err := s.ListAuditFiltered(ctx, AuditFilter{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(small) != 3 {
		t.Errorf("got %d rows, want 3", len(small))
	}
}
