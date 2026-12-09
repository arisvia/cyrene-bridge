// Package panel serves the local control plane: the pairing window switch,
// pairing approval, explicit permission grants and the status overview.
//
// The panel shares a listener with /mcp, so every route here is restricted to
// requests that really originated on this machine (docs/SECURITY.md §2.1).
package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/oauth"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
)

// Server is the panel API.
type Server struct {
	cfg    *config.Config
	store  *store.Store
	events *Broadcaster
}

// New returns a panel Server.
func New(cfg *config.Config, s *store.Store) *Server {
	return &Server{cfg: cfg, store: s, events: NewBroadcaster()}
}

// Events exposes the broadcaster so the MCP layer can publish activity.
func (p *Server) Events() *Broadcaster { return p.events }

// Register mounts the panel routes on mux.
func (p *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/status", p.local(p.handleStatus))
	mux.HandleFunc("GET /api/events", p.local(p.handleEvents))
	mux.HandleFunc("POST /api/pairing/open", p.local(p.handlePairingOpen))
	mux.HandleFunc("POST /api/pairing/close", p.local(p.handlePairingClose))
	mux.HandleFunc("POST /api/pairing/approve", p.local(p.handlePairingApprove))
	mux.HandleFunc("POST /api/pairing/reject", p.local(p.handlePairingReject))
	mux.HandleFunc("POST /api/policies/grant", p.local(p.handleGrant))
	mux.HandleFunc("POST /api/policies/revoke", p.local(p.handleRevoke))
	mux.HandleFunc("POST /api/workspaces", p.local(p.handleAddWorkspace))
	mux.HandleFunc("POST /api/connections/revoke", p.local(p.handleRevokeConnection))
	mux.HandleFunc("GET /api/audit", p.local(p.handleAudit))
}

// local wraps a handler so that only genuinely local requests reach it.
//
// Behind cloudflared the socket peer is always 127.0.0.1, so RemoteAddr proves
// nothing. Anything carrying CF-Connecting-IP or X-Forwarded-For came through
// the tunnel and is treated as public. Write methods additionally require a
// same-origin or loopback Origin header.
func (p *Server) local(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !util.IsLocalRequest(r) {
			util.WriteJSON(w, http.StatusUnauthorized, map[string]string{
				"error":   "local_only",
				"message": "The panel is only reachable from this machine.",
			})
			return
		}
		if r.Method != http.MethodGet && !p.originOK(r) {
			util.WriteJSON(w, http.StatusForbidden, map[string]string{
				"error":   "bad_origin",
				"message": "Origin must be this panel or a loopback address.",
			})
			return
		}
		next(w, r)
	}
}

func (p *Server) originOK(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Same-origin fetch() from the panel includes Origin on POST; a
		// missing header means a non-browser client such as curl, which is
		// already gated by the loopback check.
		return true
	}
	switch strings.ToLower(strings.TrimSpace(origin)) {
	case "null":
		return false
	case "http://" + strings.ToLower(r.Host), "https://" + strings.ToLower(r.Host):
		return true
	}
	return strings.HasPrefix(strings.ToLower(origin), "http://127.0.0.1:") ||
		strings.HasPrefix(strings.ToLower(origin), "http://localhost:") ||
		strings.HasPrefix(strings.ToLower(origin), "http://[::1]:")
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	if err := dec.Decode(v); err != nil {
		util.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error": "bad_json", "message": "request body must be JSON",
		})
		return false
	}
	return true
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	util.WriteJSON(w, status, map[string]string{"error": code, "message": msg})
}

// ------------------------------------------------------------------ status

func (p *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ps, err := p.store.PairingState(ctx)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "pairing state unreadable")
		return
	}
	pairings, err := p.store.ListPairings(ctx)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "pairings unreadable")
		return
	}
	conns, err := p.store.ListConnections(ctx)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "connections unreadable")
		return
	}
	workspaces, err := p.store.ListWorkspaces(ctx)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "workspaces unreadable")
		return
	}
	policies := map[string][]store.Policy{}
	for _, c := range conns {
		list, err := p.store.ListPolicies(ctx, c.ID)
		if err != nil {
			fail(w, http.StatusInternalServerError, "unavailable", "policies unreadable")
			return
		}
		if list == nil {
			list = []store.Policy{}
		}
		policies[c.ID] = list
	}
	// nil slices would serialise as null; the panel expects arrays.
	if pairings == nil {
		pairings = []store.PairingRequest{}
	}
	if conns == nil {
		conns = []store.Connection{}
	}
	if workspaces == nil {
		workspaces = []store.Workspace{}
	}

	util.WriteJSON(w, http.StatusOK, map[string]any{
		"origin": p.cfg.Origin,
		"pairing": map[string]any{
			"open":       ps.PairingOpen(),
			"open_until": ps.OpenUntil,
			"window":     int(p.cfg.PairingWindow.Seconds()),
		},
		"pairings":    pairings,
		"connections": conns,
		"workspaces":  workspaces,
		"policies":    policies,
		"now":         time.Now().Unix(),
	})
}

// ------------------------------------------------------------------ events

func (p *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "no_stream", "streaming unsupported")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch, cancel := p.events.Subscribe()
	defer cancel()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			_, _ = w.Write([]byte(": keepalive\n\n"))
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			_, _ = w.Write([]byte("event: " + ev.Type + "\ndata: " + ev.JSON + "\n\n"))
			flusher.Flush()
		}
	}
}

// ----------------------------------------------------------------- pairing

func (p *Server) handlePairingOpen(w http.ResponseWriter, r *http.Request) {
	ip, _ := util.ClientIP(r)
	ps, err := p.store.OpenPairingWindow(r.Context(), p.cfg.PairingWindow, ip)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not open the pairing window")
		return
	}
	p.events.Publish("pairing", map[string]any{"open": true, "open_until": ps.OpenUntil})
	util.WriteJSON(w, http.StatusOK, map[string]any{"open": true, "open_until": ps.OpenUntil})
}

func (p *Server) handlePairingClose(w http.ResponseWriter, r *http.Request) {
	if err := p.store.ClosePairingWindow(r.Context()); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not close the pairing window")
		return
	}
	p.events.Publish("pairing", map[string]any{"open": false})
	util.WriteJSON(w, http.StatusOK, map[string]any{"open": false})
}

func (p *Server) handlePairingApprove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &body) {
		return
	}
	// The owner types the code shown on the waiting page. Only its hash is
	// stored, so this is what binds approval to that browser session.
	code := strings.ToLower(strings.TrimSpace(body.Code))
	if len(code) != 48 || !isHex(code) {
		fail(w, http.StatusBadRequest, "bad_code", "pairing code must be 48 hex characters")
		return
	}
	// Approval grants a connection identity only. No policies row is written
	// here: the new connection starts with zero permissions.
	if err := p.store.ApprovePairing(r.Context(), util.SHA256Hex(code), oauth.ApprovedTTL); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			fail(w, http.StatusNotFound, "not_found", "pairing code expired or already used")
			return
		}
		fail(w, http.StatusInternalServerError, "unavailable", "could not approve the pairing")
		return
	}
	p.events.Publish("pairing_approved", map[string]bool{"approved": true})
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"approved": true,
		"note":     "Connection identity granted. No workspace permissions were granted; grant them explicitly.",
	})
}

func (p *Server) handlePairingReject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.ID == "" {
		fail(w, http.StatusBadRequest, "bad_request", "id is required")
		return
	}
	var pendingKey string
	err := p.store.DB().QueryRowContext(r.Context(),
		`SELECT pending_key FROM pairing_requests WHERE id = ?`, body.ID).Scan(&pendingKey)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "no such pairing request")
		return
	}
	if err := p.store.RejectPairing(r.Context(), pendingKey); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not reject the pairing")
		return
	}
	p.events.Publish("pairing_rejected", map[string]string{"id": body.ID})
	util.WriteJSON(w, http.StatusOK, map[string]any{"rejected": true})
}

// --------------------------------------------------------------- policies

func (p *Server) handleGrant(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConnectionID string `json:"connection_id"`
		WorkspaceID  string `json:"workspace_id"`
		Permission   string `json:"permission"`
		Decision     string `json:"decision"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.ConnectionID == "" || body.WorkspaceID == "" || body.Permission == "" {
		fail(w, http.StatusBadRequest, "bad_request", "connection_id, workspace_id and permission are required")
		return
	}
	if body.Decision == "" {
		body.Decision = store.DecisionAllow
	}
	if _, err := p.store.GetWorkspace(r.Context(), body.WorkspaceID); err != nil {
		fail(w, http.StatusNotFound, "unknown_workspace", "no such workspace is registered")
		return
	}
	// M1 only opens the read key. Write, delete, push and command stay deny
	// until their milestones land (docs/NEXT.md decision 4).
	if body.Permission != store.PermRead {
		fail(w, http.StatusBadRequest, "not_available",
			"only the \"read\" permission can be granted in this build; write, delete, push and command remain deny")
		return
	}
	rev, err := p.store.GrantPermission(r.Context(), body.ConnectionID, body.WorkspaceID, body.Permission, body.Decision)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	p.events.Publish("policy", map[string]string{
		"connection_id": body.ConnectionID, "workspace_id": body.WorkspaceID,
		"permission": body.Permission, "decision": body.Decision,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{"granted": true, "revision": rev})
}

func (p *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConnectionID string `json:"connection_id"`
		WorkspaceID  string `json:"workspace_id"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.ConnectionID == "" || body.WorkspaceID == "" {
		fail(w, http.StatusBadRequest, "bad_request", "connection_id and workspace_id are required")
		return
	}
	if err := p.store.RevokePolicy(r.Context(), body.ConnectionID, body.WorkspaceID); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not revoke the grant")
		return
	}
	p.events.Publish("policy_revoked", map[string]string{
		"connection_id": body.ConnectionID, "workspace_id": body.WorkspaceID,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

// -------------------------------------------------------------- workspaces

func (p *Server) handleAddWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID        string `json:"id"`
		Path      string `json:"path"`
		IsDefault bool   `json:"is_default"`
	}
	if !decode(w, r, &body) {
		return
	}
	ws, err := normalizeWorkspace(body.ID, body.Path, p.cfg.DataDir)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_workspace", err.Error())
		return
	}
	if err := p.store.AddWorkspace(r.Context(), ws.ID, ws.Path, body.IsDefault); err != nil {
		fail(w, http.StatusBadRequest, "bad_workspace", "could not register the workspace: "+err.Error())
		return
	}
	p.events.Publish("workspace", map[string]string{"id": ws.ID, "path": ws.Path})
	util.WriteJSON(w, http.StatusOK, map[string]any{"id": ws.ID, "path": ws.Path})
}

// ------------------------------------------------------------ connections

func (p *Server) handleRevokeConnection(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConnectionID string `json:"connection_id"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.ConnectionID == "" {
		fail(w, http.StatusBadRequest, "bad_request", "connection_id is required")
		return
	}
	if err := p.store.RevokeConnection(r.Context(), body.ConnectionID); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not revoke the connection")
		return
	}
	p.events.Publish("connection_revoked", map[string]string{"connection_id": body.ConnectionID})
	util.WriteJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

// ------------------------------------------------------------------ audit

func (p *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	entries, err := p.store.ListAudit(r.Context(), 100)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "audit log unreadable")
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"entries": entries})
}
