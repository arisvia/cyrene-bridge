// Package panel serves the local control plane: the pairing window switch,
// pairing approval, explicit permission grants and the status overview.
//
// The panel shares a listener with /mcp, so it does two things: it refuses
// anything that did not really originate on this machine (docs/SECURITY.md
// §2.1), and it requires a password-backed session on every route
// (docs/SECURITY.md §6). Loopback alone is not authentication.
package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/cmdrisk"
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
	auth   *Auth
	// jobs reaches the MCP layer's running commands. The panel does not own
	// the process trees, so it asks the layer that does rather than reaching
	// for a process id itself.
	jobs JobControl
}

// JobControl is the part of the MCP layer the panel needs to show and stop
// running commands. Declaring it here keeps the panel from importing the MCP
// package, the same way Publisher keeps the MCP layer from importing the
// panel.
type JobControl interface {
	// StopJob ends a command and its whole process tree, and returns once
	// they are gone.
	StopJob(id, reason string) error
	// StopJobsForConnection ends every command one connection is running, and
	// returns how many it ended. A connection whose identity was revoked must
	// not keep a build running on the owner's machine.
	StopJobsForConnection(connectionID, reason string) int
	// StopJobsForWorkspace ends every command running in one workspace for one
	// connection, and returns how many it ended.
	StopJobsForWorkspace(connectionID, workspaceID, reason string) int
	// JobLogTail returns the end of a job's two streams and their full sizes.
	JobLogTail(id string, tailBytes int64) (stdout, stderr string, outSize, errSize int64, err error)
	// ForgetConnection drops whatever the tool layer remembers about a
	// connection that no longer exists. Revoking a connection has to clear its
	// loop count too, or an entry outlives the identity it belongs to.
	ForgetConnection(connectionID string)
}

// SOTAControl is an optional interface implemented by the MCP layer to toggle
// SOTA autonomous mode from the panel without coupling existing JobControl mocks.
type SOTAControl interface {
	SOTAMode() bool
	SetSOTAMode(enabled bool)
}

// ModeControl is an optional interface implemented by the MCP layer to manage
// the 3-tier execution mode (standard / sota / unattended with TTL).
type ModeControl interface {
	ExecutionMode() (mode string, untilUnix int64)
	SetExecutionMode(mode string, ttl time.Duration) (string, int64)
}

// UnattendedTelemetry is an optional interface implemented by the MCP layer to
// expose live unattended circuit-breaker counters to the panel.
type UnattendedTelemetry interface {
	UnattendedStats() (cmds, maxCmds, failStreak, maxFailStreak int)
}

// New returns a panel Server. auth must be non-nil: every route but login
// requires a session.
func New(cfg *config.Config, s *store.Store, auth *Auth) *Server {
	return &Server{cfg: cfg, store: s, events: NewBroadcaster(), auth: auth}
}

// Events exposes the broadcaster so the MCP layer can publish activity.
func (p *Server) Events() *Broadcaster { return p.events }

// SetJobControl attaches the layer that owns running commands.
func (p *Server) SetJobControl(j JobControl) { p.jobs = j }

// Register mounts the panel routes on mux.
func (p *Server) Register(mux *http.ServeMux) {
	// Login is the only route reachable without a session, and it is still
	// limited to local requests.
	// Preflight for browser-extension callers talking to loopback /api/*.
	mux.HandleFunc("OPTIONS /api/{rest...}", p.local(p.handlePreflight))
	mux.HandleFunc("POST /api/login", p.local(p.handleLogin))
	mux.HandleFunc("POST /api/logout", p.requireSession(p.handleLogout))
	mux.HandleFunc("GET /api/status", p.requireSession(p.handleStatus))
	mux.HandleFunc("GET /api/events", p.requireSession(p.handleEvents))
	mux.HandleFunc("POST /api/pairing/open", p.requireSession(p.handlePairingOpen))
	mux.HandleFunc("POST /api/pairing/close", p.requireSession(p.handlePairingClose))
	mux.HandleFunc("POST /api/pairing/approve", p.requireSession(p.handlePairingApprove))
	mux.HandleFunc("POST /api/pairing/reject", p.requireSession(p.handlePairingReject))
	mux.HandleFunc("POST /api/policies/grant", p.requireSession(p.handleGrant))
	mux.HandleFunc("POST /api/policies/revoke", p.requireSession(p.handleRevoke))
	mux.HandleFunc("POST /api/workspaces", p.requireSession(p.handleAddWorkspace))
	mux.HandleFunc("POST /api/workspaces/remove", p.requireSession(p.handleRemoveWorkspace))
	mux.HandleFunc("POST /api/connections/revoke", p.requireSession(p.handleRevokeConnection))
	mux.HandleFunc("GET /api/audit", p.requireSession(p.handleAudit))
	// The same log as CSV, so the owner can keep a record outside the bridge.
	// It reads only, and carries the same session requirement as the log.
	mux.HandleFunc("GET /api/audit/export", p.requireSession(p.handleAuditExport))
	// The handoff: the prompt to paste into a new session, and the rule that
	// tells the other assistant to read and write the note. The second one
	// writes a file in a workspace, so it carries the same session and CSRF
	// requirements as a policy change.
	mux.HandleFunc("GET /api/handoff/prompt", p.requireSession(p.handleHandoffPrompt))
	mux.HandleFunc("POST /api/handoff/rules", p.requireSession(p.handleInstallHandoffRules))
	// Approvals. The panel is where the owner confirms a change, so these
	// carry the same session and CSRF requirements as a policy change.
	mux.HandleFunc("GET /api/approvals", p.requireSession(p.handleApprovals))
	mux.HandleFunc("POST /api/approvals/decide", p.requireSession(p.handleApprovalDecide))
	mux.HandleFunc("POST /api/approvals/decide-batch", p.requireSession(p.handleApprovalDecideBatch))
	// Running commands. Stopping one ends a process tree, so it carries the
	// same session and CSRF requirements as a policy change.
	mux.HandleFunc("GET /api/jobs", p.requireSession(p.handleJobs))
	mux.HandleFunc("GET /api/jobs/log", p.requireSession(p.handleJobLog))
	mux.HandleFunc("POST /api/jobs/stop", p.requireSession(p.handleJobStop))
	// Registered tasks are the commands the model may run by name, so
	// changing them is a policy change.
	mux.HandleFunc("GET /api/tasks", p.requireSession(p.handleTasks))
	mux.HandleFunc("POST /api/tasks", p.requireSession(p.handleSetTasks))
	// The command prefixes the owner allowed through "allow similar". They
	// are a standing exemption from the approval card, so they must be
	// visible and removable from the same place that granted them.
	mux.HandleFunc("GET /api/prefixes", p.requireSession(p.handlePrefixes))
	mux.HandleFunc("POST /api/prefixes/add", p.requireSession(p.handleAddPrefix))
	mux.HandleFunc("POST /api/prefixes/remove", p.requireSession(p.handleRemovePrefix))
	// Trash recovery so deleted files can be inspected and restored from the panel.
	mux.HandleFunc("GET /api/trash", p.requireSession(p.handleTrashList))
	mux.HandleFunc("POST /api/trash/restore", p.requireSession(p.handleTrashRestore))
	// Execution mode toggles (legacy SOTA boolean + 3-tier standard/sota/unattended).
	mux.HandleFunc("POST /api/sota", p.requireSession(p.handleSOTAMode))
	mux.HandleFunc("POST /api/mode", p.requireSession(p.handleExecutionMode))
	// Git branch & recent commit summary for workspaces.
	mux.HandleFunc("GET /api/git/summary", p.requireSession(p.handleGitSummary))
	// Scoped environment variables / secrets (write-only values, masked reads).
	mux.HandleFunc("GET /api/env", p.requireSession(p.handleEnvList))
	mux.HandleFunc("POST /api/env", p.requireSession(p.handleEnvSet))
	mux.HandleFunc("POST /api/env/delete", p.requireSession(p.handleEnvDelete))
}

// local rejects anything that did not really originate on this machine.
//
// Behind cloudflared the socket peer is always 127.0.0.1, so RemoteAddr proves
// nothing. Anything carrying CF-Connecting-IP or X-Forwarded-For came through
// the tunnel and is treated as public.
//
// This is a precondition for the panel, not an authorisation: any local
// process satisfies it. requireSession is what actually authorises.
func (p *Server) local(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !util.IsLocalRequest(r) {
			util.WriteJSON(w, http.StatusUnauthorized, map[string]string{
				"error":   "local_only",
				"message": "The panel is only reachable from this machine.",
			})
			return
		}
		p.applyCORS(w, r)
		next(w, r)
	}
}

// applyCORS echoes verified local or browser-extension origins so the Cyrene
// Bridge Chrome/Edge extension can call /api/* directly over loopback.
func (p *Server) applyCORS(w http.ResponseWriter, r *http.Request) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" || !p.originOK(r) {
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", origin)
	h.Set("Vary", "Origin")
	h.Set("Access-Control-Allow-Credentials", "true")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-CSRF-Token")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
}

func (p *Server) handlePreflight(w http.ResponseWriter, r *http.Request) {
	if !p.originOK(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// requireSession enforces a valid panel session, and for write methods a
// matching CSRF token plus an exact same-origin Origin header.
func (p *Server) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return p.local(func(w http.ResponseWriter, r *http.Request) {
		csrf, err := p.auth.sessionFromRequest(r)
		if err != nil {
			clearSessionCookies(w)
			util.WriteJSON(w, http.StatusUnauthorized, map[string]string{
				"error":   "not_authenticated",
				"message": "Sign in to the panel to continue.",
			})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// A cross-site page cannot read the CSRF cookie, so it cannot set
			// this header; a custom header also forces a preflight that the
			// same-origin policy fails.
			if !util.ConstantTimeEqual(r.Header.Get(csrfHeader), csrf) {
				util.WriteJSON(w, http.StatusForbidden, map[string]string{
					"error":   "bad_csrf",
					"message": "Missing or invalid CSRF token; reload the panel and retry.",
				})
				return
			}
			if !p.originOK(r) {
				util.WriteJSON(w, http.StatusForbidden, map[string]string{
					"error":   "bad_origin",
					"message": "Origin must be this panel exactly.",
				})
				return
			}
		}
		next(w, r)
	})
}

// originOK accepts only the exact origins this panel is served from. An empty
// Origin is refused: the panel always sends one on writes, and accepting none
// would let a plain cross-site form submission through.
// Installed browser extensions (chrome-extension://, moz-extension://) are
// also allowed on loopback since web pages cannot forge extension Origin
// headers and every route still requires a password session + CSRF token.
func (p *Server) originOK(r *http.Request) bool {
	origin := strings.ToLower(strings.TrimSpace(r.Header.Get("Origin")))
	if origin == "" || origin == "null" {
		return false
	}
	port := strconv.Itoa(p.cfg.Port)
	for _, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
		if origin == "http://"+host+":"+port {
			return true
		}
	}
	for _, prefix := range []string{"chrome-extension://", "moz-extension://"} {
		if strings.HasPrefix(origin, prefix) {
			id := origin[len(prefix):]
			if isValidExtensionID(id) {
				return true
			}
		}
	}
	return false
}

func isValidExtensionID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func (p *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	ip, _ := util.ClientIP(r)
	if ok, wait := p.auth.loginAllowed(ip); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		util.WriteJSON(w, http.StatusTooManyRequests, map[string]string{
			"error":   "locked",
			"message": "Too many failed sign-in attempts; wait before trying again.",
		})
		return
	}
	if !p.auth.verifyPassword(body.Password) {
		p.auth.recordLoginFailure(ip)
		util.WriteJSON(w, http.StatusUnauthorized, map[string]string{
			"error":   "bad_credentials",
			"message": "Incorrect panel password.",
		})
		return
	}
	p.auth.clearLoginFailures(ip)
	token, csrf, err := p.auth.sessionToken()
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not create a session")
		return
	}
	p.auth.setSessionCookies(w, token, csrf)
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"session_token": token,
		"csrf_token":    csrf,
	})
}

func (p *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	clearSessionCookies(w)
	util.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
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
	policies := make(map[string][]store.Policy, len(conns))
	if len(conns) > 0 {
		allPolicies, err := p.store.ListAllPolicies(ctx)
		if err != nil {
			fail(w, http.StatusInternalServerError, "unavailable", "policies unreadable")
			return
		}
		for _, c := range conns {
			list := allPolicies[c.ID]
			if list == nil {
				list = []store.Policy{}
			}
			policies[c.ID] = list
		}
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
	wsWithGit := enrichWorkspacesWithGit(ctx, workspaces)

	sotaEnabled := false
	execMode := "standard"
	var unattendedUntil int64
	if mc, ok := p.jobs.(ModeControl); ok {
		execMode, unattendedUntil = mc.ExecutionMode()
		sotaEnabled = execMode == "sota" || execMode == "unattended"
	} else if sc, ok := p.jobs.(SOTAControl); ok {
		sotaEnabled = sc.SOTAMode()
		if sotaEnabled {
			execMode = "sota"
		}
	}

	resp := map[string]any{
		"origin": p.cfg.Origin,
		"pairing": map[string]any{
			"open":       ps.PairingOpen(),
			"open_until": ps.OpenUntil,
			"window":     int(p.cfg.PairingWindow.Seconds()),
		},
		"pairings":         pairings,
		"connections":      conns,
		"workspaces":       wsWithGit,
		"policies":         policies,
		"sota_mode":        sotaEnabled,
		"execution_mode":   execMode,
		"unattended_until": unattendedUntil,
		"now":              time.Now().Unix(),
	}
	if ut, ok := p.jobs.(UnattendedTelemetry); ok {
		cmds, maxCmds, failStreak, maxFail := ut.UnattendedStats()
		resp["unattended_stats"] = map[string]int{
			"commands":     cmds,
			"max_commands": maxCmds,
			"fail_streak":  failStreak,
			"max_failures": maxFail,
		}
	}
	util.WriteJSON(w, http.StatusOK, resp)
}

// ------------------------------------------------------------------ events

func (p *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "no_stream", "streaming unsupported")
		return
	}
	// Refuse before writing the 200 header, so the browser's EventSource sees
	// a real error instead of an immediately closed stream.
	ch, cancel := p.events.Subscribe()
	if ch == nil {
		fail(w, http.StatusTooManyRequests, "too_many_streams",
			"Too many open event streams; close another panel tab and reload.")
		return
	}
	defer cancel()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	// Bound the lifetime so a forgotten tab cannot hold a slot forever; the
	// page's EventSource reconnects on its own.
	lifetime := time.NewTimer(30 * time.Minute)
	defer lifetime.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-lifetime.C:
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
	pendingKey, err := p.store.PendingKeyForRequest(r.Context(), body.ID)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "not_found", "pairing request expired or already handled")
		return
	}
	if err != nil {
		// A locked database or a full disk must not look like "no such
		// request": the row would still be holding a slot in the pending
		// quota and the panel would give no hint of the real problem.
		fail(w, http.StatusInternalServerError, "unavailable", "could not read the pairing request")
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
	// command is grantable now, but it never becomes allow: a command can do
	// anything the bridge's own user can do, so every one of them is confirmed
	// on its own card. Asking for allow is clamped to ask rather than
	// refused, so the panel's control works and still cannot widen it
	// (docs/SECURITY.md §4.1).
	if body.Permission == store.PermCommand && body.Decision == store.DecisionAllow {
		body.Decision = store.DecisionAsk
	}
	// push is the other permission that cannot be undone from the working
	// tree, so it never becomes allow either: it stays at ask, which means
	// every push is confirmed on its own card.
	if body.Permission == store.PermPush && body.Decision == store.DecisionAllow {
		body.Decision = store.DecisionAsk
	}
	rev, err := p.store.GrantPermission(r.Context(), body.ConnectionID, body.WorkspaceID, body.Permission, body.Decision)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	// Changing a permission invalidates what was waiting on the old one, so a
	// request approved under the previous grant cannot run under this one.
	if err := p.store.MarkStale(r.Context(), body.ConnectionID, body.WorkspaceID, body.Permission); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "the grant was made but pending requests could not be invalidated")
		return
	}
	p.events.Publish("policy", map[string]string{
		"connection_id": body.ConnectionID, "workspace_id": body.WorkspaceID,
		"permission": body.Permission, "decision": body.Decision,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{"granted": true, "revision": rev, "decision": body.Decision})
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
	// Revoking the grant invalidates what was waiting on it. Without this a
	// request created under the old grant stays pending, and approving it
	// afterwards would carry the change out with no permission left.
	if err := p.store.MarkStaleForWorkspace(r.Context(), body.ConnectionID, body.WorkspaceID); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable",
			"the grant was revoked but its pending requests could not be invalidated")
		return
	}
	// A command the connection had already started keeps running after the
	// grant is gone, and the connection can no longer stop it: stop_command
	// needs the permission it no longer has. Ending it here is what makes
	// "revoked" mean the connection is no longer doing anything.
	stopped := 0
	if p.jobs != nil {
		stopped = p.jobs.StopJobsForWorkspace(body.ConnectionID, body.WorkspaceID,
			"the grant for this workspace was revoked")
	}
	p.events.Publish("policy_revoked", map[string]string{
		"connection_id": body.ConnectionID, "workspace_id": body.WorkspaceID,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{"revoked": true, "jobs_stopped": stopped})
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

func (p *Server) handleRemoveWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &body) {
		return
	}
	id := strings.ToLower(strings.TrimSpace(body.ID))
	if id == "" {
		fail(w, http.StatusBadRequest, "bad_request", "id is required")
		return
	}
	if _, err := p.store.GetWorkspace(r.Context(), id); err != nil {
		fail(w, http.StatusNotFound, "unknown_workspace", "no such workspace is registered")
		return
	}
	stopped := 0
	if conns, err := p.store.ListConnections(r.Context()); err == nil {
		for _, c := range conns {
			_ = p.store.MarkStaleForWorkspace(r.Context(), c.ID, id)
			if p.jobs != nil {
				stopped += p.jobs.StopJobsForWorkspace(c.ID, id, "the workspace was removed")
			}
		}
	}
	if err := p.store.RemoveWorkspace(r.Context(), id); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not remove the workspace")
		return
	}
	p.events.Publish("workspace_removed", map[string]string{"id": id})
	util.WriteJSON(w, http.StatusOK, map[string]any{"removed": true, "id": id, "jobs_stopped": stopped})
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
	// What the connection was waiting to do must not survive it.
	if err := p.store.MarkStaleForConnection(r.Context(), body.ConnectionID); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "the connection was revoked but its pending requests could not be invalidated")
		return
	}
	// A revoked connection must not leave a command running. Its tokens are
	// gone, so it cannot even be told to stop what it started.
	stopped := 0
	if p.jobs != nil {
		stopped = p.jobs.StopJobsForConnection(body.ConnectionID, "the connection was revoked")
		// The loop guard's count for this identity goes with it. The connection
		// id is derived from a random refresh token, so a later pairing gets a
		// new one and cannot inherit the count anyway — but an entry that
		// outlives its connection is state the bridge is holding for nobody.
		p.jobs.ForgetConnection(body.ConnectionID)
	}
	p.events.Publish("connection_revoked", map[string]string{"connection_id": body.ConnectionID})
	util.WriteJSON(w, http.StatusOK, map[string]any{"revoked": true, "jobs_stopped": stopped})
}

// --------------------------------------------------------------- approvals

func (p *Server) handleApprovals(w http.ResponseWriter, r *http.Request) {
	// A request nobody answered in time is expired before the list is built,
	// so the panel never shows one that has really lapsed.
	if err := p.store.ExpireApprovals(r.Context()); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not expire stale requests")
		return
	}
	list, err := p.store.ListPendingApprovals(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "approvals unreadable")
		return
	}
	if list == nil {
		list = []store.Approval{}
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"approvals": list})
}

func (p *Server) handleApprovalDecide(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID       string `json:"id"`
		Decision string `json:"decision"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.ID == "" || body.Decision == "" {
		fail(w, http.StatusBadRequest, "bad_request", "id and decision are required")
		return
	}
	a, err := p.store.GetApproval(r.Context(), body.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "unknown_approval", "no such approval request")
		return
	}
	if a.Status != store.ApprovalPending {
		fail(w, http.StatusConflict, "not_pending",
			"this request was already "+a.Status+" and cannot be decided again")
		return
	}
	// Only the decisions the request itself offered may be taken, so a card
	// that shows "allow once" cannot be answered with "allow all" by a
	// hand-made request.
	allowed := false
	for _, opt := range a.AllowOptions {
		if opt == body.Decision {
			allowed = true
			break
		}
	}
	if !allowed {
		fail(w, http.StatusBadRequest, "decision_not_offered",
			"this request does not offer the decision "+body.Decision)
		return
	}

	// The decision is recorded first, so the request being decided is out of
	// the pending set before anything invalidates it. Widen-then-invalidate
	// would mark this very request stale, return 409 to the panel and leave
	// the grant widened with the change never carried out.
	if err := p.store.DecideApproval(r.Context(), body.ID, body.Decision, "", a.PolicyRevision); err != nil {
		if errors.Is(err, store.ErrApprovalNotPending) {
			fail(w, http.StatusConflict, "not_pending", "this request was decided by something else first")
			return
		}
		fail(w, http.StatusInternalServerError, "unavailable", "the decision could not be recorded")
		return
	}

	// allow_all turns the permission itself to allow, and allow_similar
	// records a command prefix. Both are policy changes and invalidate whatever
	// else was waiting on the key. The clamps the grant endpoint applies apply
	// here too: command never becomes allow and push never becomes allow.
	if body.Decision == store.ApprovalAllowAll || body.Decision == store.ApprovalAllowSimilar {
		if body.Decision == store.ApprovalAllowAll {
			if a.PermissionKey == store.PermCommand || a.PermissionKey == store.PermPush {
				// The card must not have offered it; refuse rather than widen.
				fail(w, http.StatusBadRequest, "not_available",
					"the "+a.PermissionKey+" permission cannot be widened to allow")
				return
			}
			if _, err := p.store.GrantPermission(r.Context(), a.ConnectionID, a.WorkspaceID,
				a.PermissionKey, store.DecisionAllow); err != nil {
				fail(w, http.StatusInternalServerError, "unavailable", "could not widen the permission")
				return
			}
		} else {
			// allow_similar records the command's prefix. It is offered only
			// for a command whose whole effect is described by one word, and
			// the prefix is recomputed here rather than taken from the
			// request, so a hand-made card cannot record a prefix the
			// classifier would not have produced.
			if a.PermissionKey != store.PermCommand {
				fail(w, http.StatusBadRequest, "decision_not_offered",
					"allow_similar only applies to commands")
				return
			}
			analysis := cmdrisk.Analyse(a.Command)
			if !analysis.AllowsSimilar() {
				fail(w, http.StatusBadRequest, "decision_not_offered",
					"this command has no single prefix that describes what it runs")
				return
			}
			if _, err := p.store.AddCommandPrefix(r.Context(), a.ConnectionID,
				a.WorkspaceID, analysis.Prefix); err != nil {
				fail(w, http.StatusInternalServerError, "unavailable",
					"the command prefix could not be recorded")
				return
			}
		}
		// Every other request waiting on this key is invalidated; the one
		// being decided must survive, or the decision would approve a change
		// that then never runs.
		if err := p.store.MarkStaleExcept(r.Context(), a.ConnectionID, a.WorkspaceID,
			a.PermissionKey, body.ID); err != nil {
			fail(w, http.StatusInternalServerError, "unavailable", "could not invalidate the other pending requests")
			return
		}
	}
	p.events.Publish("approval_decided", map[string]string{
		"id": body.ID, "decision": body.Decision, "connection_id": a.ConnectionID,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{"decided": true, "decision": body.Decision})
}

func (p *Server) handleApprovalDecideBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs      []string `json:"ids"`
		Decision string   `json:"decision"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.IDs) == 0 || body.Decision == "" {
		fail(w, http.StatusBadRequest, "bad_request", "ids and decision are required")
		return
	}
	if body.Decision != store.ApprovalAllowOnce && body.Decision != store.ApprovalDeny && body.Decision != store.ApprovalCancel {
		fail(w, http.StatusBadRequest, "bad_request", "batch decision only supports allow_once, deny, or cancel")
		return
	}
	okCount := 0
	failCount := 0
	for _, rawID := range body.IDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		a, err := p.store.GetApproval(r.Context(), id)
		if err != nil || a.Status != store.ApprovalPending {
			failCount++
			continue
		}
		offered := false
		for _, opt := range a.AllowOptions {
			if opt == body.Decision {
				offered = true
				break
			}
		}
		if !offered {
			failCount++
			continue
		}
		if err := p.store.DecideApproval(r.Context(), id, body.Decision, "", a.PolicyRevision); err != nil {
			failCount++
			continue
		}
		okCount++
		p.events.Publish("approval_decided", map[string]string{
			"id": id, "decision": body.Decision, "connection_id": a.ConnectionID,
		})
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": okCount, "failed": failCount, "decision": body.Decision,
	})
}

// ------------------------------------------------------------------ audit

func (p *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	// The filter is read from the query string so the panel can narrow the log
	// without a second endpoint. Every value is bound as a parameter.
	q := r.URL.Query()
	f := store.AuditFilter{
		ConnectionID:  strings.TrimSpace(q.Get("connection_id")),
		WorkspaceID:   strings.TrimSpace(q.Get("workspace_id")),
		Tool:          strings.TrimSpace(q.Get("tool")),
		PermissionKey: strings.TrimSpace(q.Get("permission")),
		Outcome:       strings.TrimSpace(q.Get("outcome")),
		Limit:         200,
	}
	// A filter value is a caller-supplied string, so each one is bounded the
	// same way an audit summary is.
	for _, v := range []*string{&f.ConnectionID, &f.WorkspaceID, &f.Tool, &f.PermissionKey, &f.Outcome} {
		if len(*v) > maxFilterValue {
			fail(w, http.StatusBadRequest, "bad_filter", "a filter value is too long")
			return
		}
	}
	if s := strings.TrimSpace(q.Get("since")); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			f.Since = n
		}
	}

	entries, err := p.store.ListAuditFiltered(r.Context(), f)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "audit log unreadable")
		return
	}
	if entries == nil {
		entries = []store.AuditEntry{}
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

// maxFilterValue bounds one audit filter value.
const maxFilterValue = 100

// -------------------------------------------------------------------- jobs

// handleJobs lists the commands the bridge has started, newest first.
//
// The panel is the owner's, so it shows every connection's jobs; the tool layer
// scopes command_status to the connection that started the job.
func (p *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := p.store.ListAllJobs(r.Context(), 100)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "the command list could not be read")
		return
	}
	if jobs == nil {
		jobs = []store.Job{}
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

// handleJobLog returns the end of a job's two streams.
//
// The tail is bounded here, not by the caller, so a log cannot be used to pull
// a whole build's output into the panel in one request.
func (p *Server) handleJobLog(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" || len(id) > maxFilterValue {
		fail(w, http.StatusBadRequest, "bad_request", "id is required")
		return
	}
	if _, err := p.store.GetJob(r.Context(), id); err != nil {
		fail(w, http.StatusNotFound, "unknown_job", "no such command")
		return
	}
	if p.jobs == nil {
		fail(w, http.StatusServiceUnavailable, "unavailable", "command control is not attached")
		return
	}
	out, errText, outSize, errSize, err := p.jobs.JobLogTail(id, maxPanelLogBytes)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "the command's output could not be read")
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"id": id, "stdout": out, "stderr": errText,
		"stdout_size": outSize, "stderr_size": errSize,
		"truncated": outSize > maxPanelLogBytes || errSize > maxPanelLogBytes,
	})
}

// maxPanelLogBytes bounds what one log request returns to the panel.
const maxPanelLogBytes = 32 << 10

func (p *Server) handleJobStop(w http.ResponseWriter, r *http.Request) {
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
	if _, err := p.store.GetJob(r.Context(), body.ID); err != nil {
		fail(w, http.StatusNotFound, "unknown_job", "no such command")
		return
	}
	if p.jobs == nil {
		fail(w, http.StatusServiceUnavailable, "unavailable", "command control is not attached")
		return
	}
	// Stopping ends a process tree, so the wait inside StopJob is what makes
	// "stopped" mean the processes are gone rather than merely signalled.
	if err := p.jobs.StopJob(body.ID, "stopped from the panel"); err != nil {
		fail(w, http.StatusConflict, "not_running", "that command is not running: "+err.Error())
		return
	}
	p.events.Publish("job_stopped", map[string]string{"id": body.ID})
	util.WriteJSON(w, http.StatusOK, map[string]any{"stopped": true})
}

// ------------------------------------------------------------------- tasks

func (p *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	if id == "" {
		fail(w, http.StatusBadRequest, "bad_request", "workspace_id is required")
		return
	}
	tasks, err := p.store.GetTasks(r.Context(), id)
	if err != nil {
		fail(w, http.StatusNotFound, "unknown_workspace", "no such workspace is registered")
		return
	}
	if tasks == nil {
		tasks = []store.Task{}
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (p *Server) handleSetTasks(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceID string       `json:"workspace_id"`
		Tasks       []store.Task `json:"tasks"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.WorkspaceID == "" {
		fail(w, http.StatusBadRequest, "bad_request", "workspace_id is required")
		return
	}
	if _, err := p.store.GetWorkspace(r.Context(), body.WorkspaceID); err != nil {
		fail(w, http.StatusNotFound, "unknown_workspace", "no such workspace is registered")
		return
	}
	// SetTasks validates names, argument vectors and sizes, so a registry that
	// would make run_task ambiguous or unsafe is refused rather than stored.
	if err := p.store.SetTasks(r.Context(), body.WorkspaceID, body.Tasks); err != nil {
		fail(w, http.StatusBadRequest, "bad_task", err.Error())
		return
	}
	// A command that was waiting for the owner under the old registry is no
	// longer the command that would run, so what was pending is invalidated.
	if err := p.store.MarkStaleForWorkspaceKey(r.Context(), body.WorkspaceID, store.PermCommand); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable",
			"the tasks were saved but pending requests could not be invalidated")
		return
	}
	p.events.Publish("tasks", map[string]string{"workspace_id": body.WorkspaceID})
	util.WriteJSON(w, http.StatusOK, map[string]any{"saved": true, "count": len(body.Tasks)})
}

// ----------------------------------------------------------------- prefixes

func (p *Server) handlePrefixes(w http.ResponseWriter, r *http.Request) {
	conn := strings.TrimSpace(r.URL.Query().Get("connection_id"))
	ws := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	if conn == "" || ws == "" {
		fail(w, http.StatusBadRequest, "bad_request", "connection_id and workspace_id are required")
		return
	}
	list, err := p.store.CommandPrefixes(r.Context(), conn, ws)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "the allowed prefixes could not be read")
		return
	}
	if list == nil {
		list = []string{}
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"prefixes": list})
}

func (p *Server) handleAddPrefix(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConnectionID string `json:"connection_id"`
		WorkspaceID  string `json:"workspace_id"`
		Prefix       string `json:"prefix"`
	}
	if !decode(w, r, &body) {
		return
	}
	conn := strings.TrimSpace(body.ConnectionID)
	ws := strings.TrimSpace(body.WorkspaceID)
	raw := strings.TrimSpace(body.Prefix)
	if conn == "" || ws == "" || raw == "" {
		fail(w, http.StatusBadRequest, "bad_request", "connection_id, workspace_id and prefix are required")
		return
	}
	analysis := cmdrisk.Analyse(raw)
	if !analysis.AllowsSimilar() {
		fail(w, http.StatusBadRequest, "bad_prefix",
			"prefix cannot be auto-allowed (avoid high-risk commands, shell operators, or empty prefixes)")
		return
	}
	list, err := p.store.AddCommandPrefix(r.Context(), conn, ws, analysis.Prefix)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "no_policy",
			"grant at least one permission for this connection and workspace before adding command prefixes")
		return
	}
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_prefix", err.Error())
		return
	}
	_ = p.store.MarkStale(r.Context(), conn, ws, store.PermCommand)
	p.events.Publish("prefix_added", map[string]string{
		"connection_id": conn, "workspace_id": ws, "prefix": analysis.Prefix,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"added": true, "prefix": analysis.Prefix, "prefixes": list,
	})
}

func (p *Server) handleRemovePrefix(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ConnectionID string `json:"connection_id"`
		WorkspaceID  string `json:"workspace_id"`
		Prefix       string `json:"prefix"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.ConnectionID == "" || body.WorkspaceID == "" || body.Prefix == "" {
		fail(w, http.StatusBadRequest, "bad_request",
			"connection_id, workspace_id and prefix are required")
		return
	}
	if err := p.store.RemoveCommandPrefix(r.Context(), body.ConnectionID,
		body.WorkspaceID, body.Prefix); err != nil {
		fail(w, http.StatusNotFound, "unknown_prefix", "that prefix is not allowed")
		return
	}
	// Removing a prefix changes what a waiting request would be decided
	// against, so what is pending is invalidated.
	if err := p.store.MarkStale(r.Context(), body.ConnectionID, body.WorkspaceID, store.PermCommand); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable",
			"the prefix was removed but pending requests could not be invalidated")
		return
	}
	p.events.Publish("prefix_removed", map[string]string{
		"connection_id": body.ConnectionID, "workspace_id": body.WorkspaceID,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{"removed": true})
}

// ------------------------------------------------------------------ SOTA mode

func (p *Server) handleSOTAMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decode(w, r, &body) {
		return
	}
	sc, ok := p.jobs.(SOTAControl)
	if !ok {
		fail(w, http.StatusServiceUnavailable, "unavailable", "SOTA mode control is not attached")
		return
	}
	sc.SetSOTAMode(body.Enabled)
	p.events.Publish("sota_mode", map[string]bool{"enabled": body.Enabled})
	util.WriteJSON(w, http.StatusOK, map[string]any{"enabled": body.Enabled})
}

func (p *Server) handleExecutionMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode       string `json:"mode"`
		TTLMinutes int    `json:"ttl_minutes"`
	}
	if !decode(w, r, &body) {
		return
	}
	mc, ok := p.jobs.(ModeControl)
	if !ok {
		fail(w, http.StatusServiceUnavailable, "unavailable", "execution mode control is not attached")
		return
	}
	ttl := time.Duration(body.TTLMinutes) * time.Minute
	mode, until := mc.SetExecutionMode(body.Mode, ttl)
	sotaEnabled := mode == "sota" || mode == "unattended"
	payload := map[string]any{
		"mode":             mode,
		"sota_mode":        sotaEnabled,
		"unattended_until": until,
	}
	p.events.Publish("execution_mode", payload)
	util.WriteJSON(w, http.StatusOK, payload)
}
