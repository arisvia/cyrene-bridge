package policy

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/arisvia/cyrene-bridge/internal/store"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// A brand new connection has no policy row, so every permission key must be
// denied. This is the property that makes approving a pairing harmless.
func TestMissingPolicyRowDeniesEverything(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	e := New(s)

	for _, key := range []string{
		store.PermRead, store.PermWrite, store.PermDelete, store.PermPush, store.PermCommand,
	} {
		if got := e.Check(ctx, "conn-new", "ws-1", key); got != Deny {
			t.Errorf("Check(ungranted, %q) = %v, want Deny", key, got)
		}
	}
}

// Granting one key must not leak the others.
func TestGrantReadLeavesOtherKeysDenied(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	e := New(s)

	if err := s.AddWorkspace(ctx, "ws-1", t.TempDir(), true); err != nil {
		t.Fatalf("add workspace: %v", err)
	}
	if _, err := s.GrantPermission(ctx, "conn-1", "ws-1", store.PermRead, store.DecisionAllow); err != nil {
		t.Fatalf("grant read: %v", err)
	}

	if got := e.Check(ctx, "conn-1", "ws-1", store.PermRead); got != Allow {
		t.Errorf("read = %v, want Allow", got)
	}
	for _, key := range []string{store.PermWrite, store.PermDelete, store.PermPush, store.PermCommand} {
		if got := e.Check(ctx, "conn-1", "ws-1", key); got != Deny {
			t.Errorf("%s = %v, want Deny after granting only read", key, got)
		}
	}
}

// A grant is scoped to one connection: another connection sees nothing.
func TestGrantIsPerConnection(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	e := New(s)

	if err := s.AddWorkspace(ctx, "ws-1", t.TempDir(), true); err != nil {
		t.Fatalf("add workspace: %v", err)
	}
	if _, err := s.GrantPermission(ctx, "conn-1", "ws-1", store.PermRead, store.DecisionAllow); err != nil {
		t.Fatalf("grant read: %v", err)
	}

	if got := e.Check(ctx, "conn-2", "ws-1", store.PermRead); got != Deny {
		t.Errorf("other connection read = %v, want Deny", got)
	}
	if got := e.Check(ctx, "conn-1", "ws-2", store.PermRead); got != Deny {
		t.Errorf("other workspace read = %v, want Deny", got)
	}
}

func TestEmptyIdentifiersDeny(t *testing.T) {
	ctx := context.Background()
	e := New(newStore(t))

	cases := [][3]string{
		{"", "ws-1", store.PermRead},
		{"conn-1", "", store.PermRead},
		{"conn-1", "ws-1", ""},
		{"conn-1", "ws-1", "not-a-key"},
	}
	for _, tc := range cases {
		if got := e.Check(ctx, tc[0], tc[1], tc[2]); got != Deny {
			t.Errorf("Check(%q, %q, %q) = %v, want Deny", tc[0], tc[1], tc[2], got)
		}
	}
}

func TestRevokingConnectionRemovesGrants(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	e := New(s)

	if err := s.AddWorkspace(ctx, "ws-1", t.TempDir(), true); err != nil {
		t.Fatalf("add workspace: %v", err)
	}
	if _, err := s.GrantPermission(ctx, "conn-1", "ws-1", store.PermRead, store.DecisionAllow); err != nil {
		t.Fatalf("grant read: %v", err)
	}
	if err := s.RevokeConnection(ctx, "conn-1"); err != nil {
		t.Fatalf("revoke connection: %v", err)
	}
	if got := e.Check(ctx, "conn-1", "ws-1", store.PermRead); got != Deny {
		t.Errorf("read after revoke = %v, want Deny", got)
	}
}

func TestPairingWindowDefaultsClosed(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	ps, err := s.PairingState(ctx)
	if err != nil {
		t.Fatalf("pairing state: %v", err)
	}
	if ps.PairingOpen() {
		t.Fatal("the pairing window must be closed by default")
	}
	if ps.OpenUntil != 0 {
		t.Errorf("open_until = %d, want 0", ps.OpenUntil)
	}
}

func TestGrantPermissionRejectsUnknownKeys(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.AddWorkspace(ctx, "ws-1", t.TempDir(), true); err != nil {
		t.Fatalf("add workspace: %v", err)
	}
	if _, err := s.GrantPermission(ctx, "conn-1", "ws-1", "read; DROP TABLE policies", store.DecisionAllow); err == nil {
		t.Fatal("expected an error for an unknown permission key")
	}
	if _, err := s.GrantPermission(ctx, "conn-1", "ws-1", store.PermRead, "maybe"); err == nil {
		t.Fatal("expected an error for an invalid decision")
	}
}
