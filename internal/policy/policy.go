// Package policy decides whether a tool call may run.
//
// The unit of policy is (connection, workspace). A missing row is deny for
// every permission key; there is no default grant anywhere in this package.
package policy

import (
	"context"
	"errors"
	"fmt"

	"github.com/arisvia/cyrene-bridge/internal/store"
)

// Engine answers permission questions against the store.
type Engine struct {
	store *store.Store
}

// New returns an Engine backed by s.
func New(s *store.Store) *Engine { return &Engine{store: s} }

// Decision is the outcome of a policy check.
type Decision string

// Possible decisions.
const (
	Allow Decision = "allow"
	Ask   Decision = "ask"
	Deny  Decision = "deny"
)

// Check returns the decision for (connection, workspace, permission key).
//
// Any of: unknown connection, unknown workspace, missing policy row, store
// error, unknown permission key -> Deny. Callers must not second-guess this
// by falling back to a default.
func (e *Engine) Check(ctx context.Context, connectionID, workspaceID, permKey string) Decision {
	d, _ := e.CheckPolicy(ctx, connectionID, workspaceID, permKey)
	return d
}

// CheckPolicy is Check plus the backing policy row when the decision is Allow
// or Ask, so callers that also need the revision or sibling permission keys
// do not query the database a second time.
func (e *Engine) CheckPolicy(ctx context.Context, connectionID, workspaceID, permKey string) (Decision, *store.Policy) {
	if connectionID == "" || workspaceID == "" || permKey == "" {
		return Deny, nil
	}
	p, err := e.store.GetPolicy(ctx, connectionID, workspaceID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			// A database failure must not become an accidental grant.
			return Deny, nil
		}
		return Deny, nil
	}
	d := p.Perm(permKey)
	switch d {
	case string(Allow):
		return Allow, p
	case string(Ask):
		return Ask, p
	default:
		return Deny, nil
	}
}

// DenialMessage builds an actionable error for the model: what was refused and
// what the owner has to do to make it possible.
func DenialMessage(connectionID, workspaceID, permKey, tool string) string {
	return fmt.Sprintf(
		"Denied: connection %s has no %q permission for workspace %q, so %s cannot run. "+
			"This is the default for every new connection. "+
			"Ask the owner to open the Cyrene Bridge panel and grant %q for this workspace to this connection, then retry.",
		shortID(connectionID), permKey, workspaceID, tool, permKey)
}

// shortID trims a connection id for display: "Gemini · 78b697bb".
func shortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}
