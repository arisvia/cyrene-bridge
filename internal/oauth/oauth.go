// Package oauth implements the authorization server Gemini's Connected Apps
// platform talks to: discovery, dynamic client registration, the pairing
// authorize flow, the token endpoint and revocation.
//
// The go-sdk's auth package only verifies bearer tokens, so everything in
// here is hand-written (docs/PROTOCOL.md §3-§4).
package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// Lifetimes.
const (
	AccessTokenTTL  = 30 * time.Minute
	RefreshTokenTTL = 90 * 24 * time.Hour
	CodeTTL         = 3 * time.Minute
	PendingTTL      = 10 * time.Minute
	ApprovedTTL     = 3 * time.Minute
	ClientTTL       = 365 * 24 * time.Hour

	maxClients       = 256
	maxPending       = 16
	scopeBridge      = "bridge"
	pairingCodeBytes = 24

	// maxStateBytes bounds the opaque state the platform echoes back through the
	// authorization request. RFC 6749 leaves its length undefined, and Gemini
	// sends one well past a kilobyte, so the cap exists only to keep a single
	// query string from being used to fill the pending table — the whole
	// request is already bounded by the server's MaxHeaderBytes (64 KiB).
	// Measured against the live platform on 2026-12-10; see docs/PROTOCOL.md §7.
	maxStateBytes = 8 << 10
)

// Server is the OAuth authorization server.
type Server struct {
	cfg   *config.Config
	store *store.Store

	mu        sync.Mutex
	rateLimit map[string]*bucket
}

// New returns a Server.
func New(cfg *config.Config, s *store.Store) *Server {
	return &Server{cfg: cfg, store: s, rateLimit: make(map[string]*bucket)}
}

// ---------------------------------------------------------------- discovery

// AuthServerMeta is the RFC 8414 metadata. It is hand-rolled rather than
// oauthex.AuthServerMeta because that type requires jwks_uri, and this server
// issues opaque tokens instead of JWTs.
type AuthServerMeta struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	RevocationEndpoint                string   `json:"revocation_endpoint"`
	ScopesSupported                   []string `json:"scopes_supported"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	ResponseModesSupported            []string `json:"response_modes_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

func (s *Server) meta() AuthServerMeta {
	base := s.cfg.Issuer
	return AuthServerMeta{
		Issuer:                            base,
		AuthorizationEndpoint:             base + "/oauth/authorize",
		TokenEndpoint:                     base + "/oauth/token",
		RegistrationEndpoint:              base + "/oauth/register",
		RevocationEndpoint:                base + "/oauth/revoke",
		ScopesSupported:                   []string{scopeBridge},
		ResponseTypesSupported:            []string{"code"},
		ResponseModesSupported:            []string{"query"},
		GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported:     []string{"S256"},
		TokenEndpointAuthMethodsSupported: []string{"none", "client_secret_post"},
	}
}

// HandleAuthorizationServerMetadata serves /.well-known/oauth-authorization-server
// and /.well-known/openid-configuration. Both must answer 200 with the same
// JSON: the platform takes the first URL that responds at all, error
// responses included, so neither may fall through to the panel's catch-all.
func (s *Server) HandleAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	util.NoStoreHeaders(w)
	util.WriteJSON(w, http.StatusOK, s.meta())
}

// HandleProtectedResourceMetadata serves the RFC 9728 document for /mcp.
func (s *Server) HandleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	util.NoStoreHeaders(w)
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.cfg.Resource,
		"authorization_servers":    []string{s.cfg.Issuer},
		"scopes_supported":         []string{scopeBridge},
		"bearer_methods_supported": []string{"header"},
	})
}

// ---------------------------------------------------------- token verifier

// VerifyAccessToken is the auth.TokenVerifier used by /mcp. The connection id
// travels in TokenInfo.UserID so the tool layer can attribute the call.
func (s *Server) VerifyAccessToken(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	if token == "" {
		return nil, fmt.Errorf("%w: empty token", auth.ErrInvalidToken)
	}
	rec, err := s.store.LookupToken(ctx, store.KindAccess, util.SHA256Hex(token))
	if err != nil {
		return nil, fmt.Errorf("%w: unknown access token", auth.ErrInvalidToken)
	}
	if rec.Resource != s.cfg.Resource {
		return nil, fmt.Errorf("%w: token was issued for another resource", auth.ErrInvalidToken)
	}
	if time.Now().Unix() >= rec.ExpiresAt {
		return nil, fmt.Errorf("%w: access token expired", auth.ErrInvalidToken)
	}
	return &auth.TokenInfo{
		Scopes:     strings.Fields(rec.Scopes),
		Expiration: time.Unix(rec.ExpiresAt, 0),
		UserID:     rec.ConnectionID, // connection id, for audit attribution
	}, nil
}

// ----------------------------------------------------------- redirect URIs

var redirectHosts = map[string]bool{
	"oauth-redirect.googleusercontent.com":         true,
	"oauth-redirect-sandbox.googleusercontent.com": true,
	"oauth-redirect-test.googleusercontent.com":    true,
}

// ValidRedirectURI implements the whitelist in docs/PROTOCOL.md §4.2.
func ValidRedirectURI(raw string) bool {
	// Refuse anything our parser and a browser might read differently: a
	// backslash or a control character in the path would let the two disagree
	// about where the callback really points.
	if strings.ContainsAny(raw, "\\") || strings.ContainsFunc(raw, unicode.IsControl) || strings.Contains(raw, " ") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Fragment != "" || u.RawQuery != "" {
		return false
	}
	if u.User != nil || u.Port() != "" {
		return false
	}
	if !redirectHosts[strings.ToLower(u.Hostname())] {
		return false
	}
	// The path must be /r/<id> or /a/<id> with a real, non-empty id and no
	// traversal: a prefix check alone accepts "/r/", "/r/../x" and "/r//x",
	// and our parser and the browser need not agree on where those end up.
	prefix := ""
	for _, p := range []string{"/r/", "/a/"} {
		if strings.HasPrefix(u.Path, p) {
			prefix = p
			break
		}
	}
	if prefix == "" {
		return false
	}
	// Check the decoded path too: a backslash can arrive percent-encoded
	// (%5C) and then mean a separator to one parser and a character to
	// another. A raw "%5C" never contains a literal backslash, so the check on
	// the unparsed string above cannot see it.
	if strings.Contains(u.Path, "\\") || strings.ContainsFunc(u.Path, unicode.IsControl) {
		return false
	}
	// Slice from the prefix that was actually matched, never from a literal
	// offset: the two must not be able to drift apart.
	for _, seg := range strings.Split(strings.TrimPrefix(u.Path, prefix), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	// An encoded slash is the one remaining encoding that can make the server
	// and the browser disagree about where a segment ends. Encoding a harmless
	// character (for example %2D for "-") does not, and rejecting it would
	// turn a valid Google callback into invalid_redirect_uri. Dot segments
	// are already covered above, because Go decodes %2e%2e into "..".
	if strings.Contains(strings.ToUpper(u.RawPath), "%2F") {
		return false
	}
	return true
}

// --------------------------------------------------------------- rate limit

type bucket struct {
	count   int
	resetAt time.Time
}

// maxRateLimitKeys bounds the limiter's memory. A caller that can vary its
// source address (or forge a proxy header on a path that trusts one) must not
// be able to grow the map without limit between sweeps.
const maxRateLimitKeys = 8192

// allow returns true when the caller may proceed. limit is per window.
func (s *Server) allow(key string, limit int, window time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	b, ok := s.rateLimit[key]
	if !ok || now.After(b.resetAt) {
		if !ok && len(s.rateLimit) >= maxRateLimitKeys {
			s.evictOldestLocked()
		}
		s.rateLimit[key] = &bucket{count: 1, resetAt: now.Add(window)}
		return true
	}
	if b.count >= limit {
		return false
	}
	b.count++
	return true
}

// evictOldestLocked drops expired buckets first and, if that frees nothing,
// the bucket closest to expiry. The caller must hold s.mu.
func (s *Server) evictOldestLocked() {
	now := time.Now()
	for k, b := range s.rateLimit {
		if now.After(b.resetAt) {
			delete(s.rateLimit, k)
		}
	}
	if len(s.rateLimit) < maxRateLimitKeys {
		return
	}
	var oldestKey string
	var oldest time.Time
	for k, b := range s.rateLimit {
		if oldestKey == "" || b.resetAt.Before(oldest) {
			oldestKey, oldest = k, b.resetAt
		}
	}
	if oldestKey != "" {
		delete(s.rateLimit, oldestKey)
	}
}

// forget resets the bucket for a key (used after a successful pairing so the
// owner is not throttled by their own retries).
func (s *Server) forget(key string) {
	s.mu.Lock()
	delete(s.rateLimit, key)
	s.mu.Unlock()
}

// SweepRateLimits drops expired buckets. Called from the cleanup loop.
func (s *Server) SweepRateLimits() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, b := range s.rateLimit {
		if now.After(b.resetAt) {
			delete(s.rateLimit, k)
		}
	}
}

func rateKey(kind, ip string) string { return kind + "|" + ip }

// -------------------------------------------------------------- DCR

type registerRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri"`
	LogoURI                 string   `json:"logo_uri"`
	Scope                   string   `json:"scope"`
	Contacts                []string `json:"contacts"`
	TOSURI                  string   `json:"tos_uri"`
	PolicyURI               string   `json:"policy_uri"`
	JWKSURI                 string   `json:"jwks_uri"`
	SoftwareID              string   `json:"software_id"`
	SoftwareVersion         string   `json:"software_version"`
	InitialAccessToken      string   `json:"initial_access_token"`
}

func (r registerRequest) sanitized() registerRequest {
	// The stored copy is echoed back to the client and shown in the panel, so
	// keep only fields that are useful and bounded.
	trim := func(s string, max int) string {
		s = strings.TrimSpace(s)
		if len(s) > max {
			s = s[:max]
		}
		return s
	}
	r.ClientName = trim(r.ClientName, 120)
	r.ClientURI = trim(r.ClientURI, 300)
	r.LogoURI = trim(r.LogoURI, 300)
	r.Scope = trim(r.Scope, 120)
	r.SoftwareID = trim(r.SoftwareID, 120)
	r.SoftwareVersion = trim(r.SoftwareVersion, 60)
	r.InitialAccessToken = ""
	if len(r.Contacts) > 5 {
		r.Contacts = r.Contacts[:5]
	}
	for i := range r.Contacts {
		r.Contacts[i] = trim(r.Contacts[i], 120)
	}
	return r
}

// HandleRegister implements RFC 7591 dynamic client registration.
//
// A client id is not a security boundary: this is a public client with PKCE
// and no secret. The protection against strangers is the pairing window plus
// zero-permission connections.
func (s *Server) HandleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	util.NoStoreHeaders(w)

	ip, _ := util.ClientIP(r)
	if !s.allow(rateKey("register-ip", ip), 10, time.Hour) {
		util.WriteOAuthError(w, http.StatusTooManyRequests, "invalid_client_metadata",
			"too many registrations from this address; try again later")
		return
	}
	if !s.allow(rateKey("register-global", "*"), 30, 10*time.Minute) {
		util.WriteOAuthError(w, http.StatusTooManyRequests, "invalid_client_metadata",
			"registration is temporarily rate limited")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "request body is too large or unreadable")
		return
	}
	if s.cfg.DCRToken != "" {
		var probe struct {
			InitialAccessToken string `json:"initial_access_token"`
		}
		_ = json.Unmarshal(body, &probe)
		if !util.ConstantTimeEqual(probe.InitialAccessToken, s.cfg.DCRToken) {
			util.WriteOAuthError(w, http.StatusUnauthorized, "invalid_client_metadata",
				"a valid initial_access_token is required to register")
			return
		}
	}

	var req registerRequest
	if err := json.Unmarshal(body, &req); err != nil {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "request body must be JSON")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 8 {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri",
			"redirect_uris must contain between 1 and 8 entries")
		return
	}
	for _, u := range req.RedirectURIs {
		if !ValidRedirectURI(u) {
			util.WriteOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri",
				"redirect_uri is not on the allowlist of Google callback URLs")
			return
		}
	}
	for _, gt := range req.GrantTypes {
		if gt != "authorization_code" && gt != "refresh_token" {
			util.WriteOAuthError(w, http.StatusBadRequest, "invalid_client_metadata",
				"unsupported grant_type "+gt)
			return
		}
	}
	if req.TokenEndpointAuthMethod != "" &&
		req.TokenEndpointAuthMethod != "none" && req.TokenEndpointAuthMethod != "client_secret_post" {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_client_metadata",
			"unsupported token_endpoint_auth_method")
		return
	}
	if req.Scope != "" {
		for _, sc := range strings.Fields(req.Scope) {
			if sc != scopeBridge {
				util.WriteOAuthError(w, http.StatusBadRequest, "invalid_client_metadata",
					"unsupported scope "+sc)
				return
			}
		}
	}

	n, err := s.store.CountClients(r.Context())
	if err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "registration failed")
		return
	}
	if n >= maxClients {
		util.WriteOAuthError(w, http.StatusTooManyRequests, "invalid_client_metadata",
			"client limit reached")
		return
	}

	clientID, err := util.RandomHex(16)
	if err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "registration failed")
		return
	}
	sanitized := req.sanitized()
	metaJSON, _ := json.Marshal(sanitized)
	redirectJSON, _ := json.Marshal(req.RedirectURIs)

	var secret, secretHash string
	if req.TokenEndpointAuthMethod == "client_secret_post" {
		if secret, err = util.RandomToken(32); err != nil {
			util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "registration failed")
			return
		}
		secretHash = util.SHA256Hex(secret)
	}
	now := time.Now()
	if err := s.store.InsertClient(r.Context(), store.Client{
		ID:           clientID,
		SecretHash:   secretHash,
		RedirectURIs: string(redirectJSON),
		MetadataJSON: string(metaJSON),
		CreatedAt:    now.Unix(),
		ExpiresAt:    now.Add(ClientTTL).Unix(),
	}); err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "registration failed")
		return
	}

	resp := map[string]any{
		"client_id":                  clientID,
		"client_id_issued_at":        now.Unix(),
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": firstNonEmpty(req.TokenEndpointAuthMethod, "none"),
	}
	if sanitized.ClientName != "" {
		resp["client_name"] = sanitized.ClientName
	}
	if sanitized.ClientURI != "" {
		resp["client_uri"] = sanitized.ClientURI
	}
	if secret != "" {
		resp["client_secret"] = secret
		resp["client_secret_expires_at"] = 0
	}
	util.WriteJSON(w, http.StatusCreated, resp)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ------------------------------------------------------------- authorize

type authorizeParams struct {
	ClientID            string `json:"client_id"`
	RedirectURI         string `json:"redirect_uri"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	State               string `json:"state"`
	Scope               string `json:"scope"`
	Resource            string `json:"resource"`
}

// HandleAuthorize implements the pairing flow in docs/PROTOCOL.md §4.3.
//
// Step 0 is the pairing window: while it is closed no record is created at
// all, which is what makes "knowing the domain" worthless to a stranger.
func (s *Server) HandleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	util.NoStoreHeaders(w)

	// An approved pairing is polled by the waiting page with ?pair=<code>.
	// The poll is rate limited by client IP too, so it cannot be used to
	// enumerate pairing codes or to hammer the database.
	if code := r.URL.Query().Get("pair"); code != "" {
		ip, _ := util.ClientIP(r)
		if !s.allow(rateKey("pair-poll", ip), 40, time.Minute) {
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		s.servePairingStatus(w, r, code)
		return
	}

	ps, err := s.store.PairingState(r.Context())
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ps.PairingOpen() {
		writeClosedPage(w)
		return
	}

	q := r.URL.Query()
	params := authorizeParams{
		ClientID:            q.Get("client_id"),
		RedirectURI:         q.Get("redirect_uri"),
		CodeChallenge:       q.Get("code_challenge"),
		CodeChallengeMethod: q.Get("code_challenge_method"),
		State:               q.Get("state"),
		Scope:               q.Get("scope"),
		Resource:            q.Get("resource"),
	}

	client, err := s.store.GetClient(r.Context(), params.ClientID)
	if err != nil {
		writeAuthorizeError(w, http.StatusBadRequest, "invalid_request", "unknown client_id; register first")
		return
	}
	if !clientAllowsRedirect(client, params.RedirectURI) {
		writeAuthorizeError(w, http.StatusBadRequest, "invalid_request", "redirect_uri is not registered for this client")
		return
	}
	if q.Get("response_type") != "code" {
		writeAuthorizeError(w, http.StatusBadRequest, "unsupported_response_type", "response_type must be code")
		return
	}
	if params.CodeChallenge == "" || len(params.CodeChallenge) > 128 {
		writeAuthorizeError(w, http.StatusBadRequest, "invalid_request", "code_challenge is required (PKCE)")
		return
	}
	if params.CodeChallengeMethod != "S256" {
		writeAuthorizeError(w, http.StatusBadRequest, "invalid_request", "code_challenge_method must be S256")
		return
	}
	for _, sc := range strings.Fields(params.Scope) {
		if sc != scopeBridge {
			writeAuthorizeError(w, http.StatusBadRequest, "invalid_scope", "unsupported scope "+sc)
			return
		}
	}
	if params.Resource != "" && params.Resource != s.cfg.Resource {
		writeAuthorizeError(w, http.StatusBadRequest, "invalid_target", "resource must be "+s.cfg.Resource)
		return
	}
	if len(params.State) > maxStateBytes {
		slog.Warn("oversized state rejected", "bytes", len(params.State), "limit", maxStateBytes)
		writeAuthorizeError(w, http.StatusBadRequest, "invalid_request", "state is too long")
		return
	}
	if len(params.State) > 1024 {
		// Not an error: record what the platform actually sends so the limit
		// above is measured rather than guessed.
		slog.Info("long state accepted", "bytes", len(params.State))
	}

	ip, _ := util.ClientIP(r)
	if !s.allow(rateKey("authorize-ip", ip), 5, 10*time.Minute) {
		writeAuthorizeError(w, http.StatusTooManyRequests, "temporarily_unavailable",
			"too many pairing attempts from this address; wait a few minutes")
		return
	}
	pending, err := s.store.CountPendingPairings(r.Context())
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if pending >= maxPending {
		writeAuthorizeError(w, http.StatusTooManyRequests, "temporarily_unavailable",
			"too many pending pairings; approve or wait for them to expire")
		return
	}

	pairingCode, err := util.RandomHex(pairingCodeBytes)
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	requestID, err := util.RandomHex(16)
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	params.Scope = scopeBridge
	paramsJSON, _ := json.Marshal(params)
	now := time.Now()
	if err := s.store.InsertPairing(r.Context(), store.PairingRequest{
		ID:          "pr_" + requestID,
		PendingKey:  util.SHA256Hex(pairingCode),
		ClientID:    params.ClientID,
		ClientName:  client.RegisteredName,
		RedirectURI: params.RedirectURI,
		ClientIP:    ip,
		UserAgent:   truncate(r.UserAgent(), 200),
		CreatedAt:   now.Unix(),
		ExpiresAt:   now.Add(PendingTTL).Unix(),
	}, string(paramsJSON)); err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	writeWaitingPage(w, pairingCode)
}

// servePairingStatus answers the waiting page's 4-second poll. Once the owner
//
// Claiming the pending record and storing the code happen in one transaction,
// so two concurrent polls of the same pairing code cannot both mint a code.
func (s *Server) servePairingStatus(w http.ResponseWriter, r *http.Request, pairingCode string) {
	if len(pairingCode) != pairingCodeBytes*2 {
		writeWaitingPage(w, "")
		return
	}
	key := util.SHA256Hex(pairingCode)
	st, err := s.store.LookupPending(r.Context(), key)
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if !st.Exists {
		// Expired, already claimed, or never existed. Do not say which.
		writeClosedPage(w)
		return
	}
	if !st.Approved {
		writeWaitingPage(w, pairingCode)
		return
	}
	code, err := util.RandomToken(32)
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	_, paramsJSON, err := s.store.ConsumeApprovedPending(r.Context(), key, util.SHA256Hex(code), CodeTTL)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// A concurrent poll won the race; answer as if it had expired.
			writeClosedPage(w)
			return
		}
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	// Use the parameters the transaction actually claimed, not the ones read
	// before it, so a concurrent approval cannot change what is signed.
	var params authorizeParams
	if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	redirect, err := url.Parse(params.RedirectURI)
	if err != nil {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	rq := redirect.Query()
	rq.Set("code", code)
	if params.State != "" {
		rq.Set("state", params.State)
	}
	redirect.RawQuery = rq.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func clientAllowsRedirect(c *store.Client, uri string) bool {
	if !ValidRedirectURI(uri) {
		return false
	}
	var list []string
	if err := json.Unmarshal([]byte(c.RedirectURIs), &list); err != nil {
		return false
	}
	for _, u := range list {
		if u == uri {
			return true
		}
	}
	return false
}

func truncate(s string, max int) string {
	if len(s) > max {
		return s[:max]
	}
	return s
}

// ------------------------------------------------------------------ token

// HandleToken implements the code and refresh grants.
//
// The refresh grant returns the *same* refresh token and only extends its
// expiry. Rotating it would make Google re-prompt the user to link the app
// again and again (docs/PROTOCOL.md §4.4).
func (s *Server) HandleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	util.NoStoreHeaders(w)

	// Rate limit before anything else: this endpoint authenticates clients and
	// consumes codes, so it must not be a free oracle.
	ip, _ := util.ClientIP(r)
	if !s.allow(rateKey("token", ip), 30, time.Minute) {
		util.WriteOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable",
			"too many token requests from this address")
		return
	}

	// ParseForm reads the whole body into memory, so cap it first.
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_request", "form-encoded body expected")
		return
	}
	clientID, clientSecret := clientCredentials(r)
	client, err := s.store.GetClient(r.Context(), clientID)
	if err != nil {
		// One message for "no such client" and "wrong secret": a caller must
		// not be able to enumerate registered client ids.
		util.WriteOAuthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}
	if client.SecretHash != "" && !util.ConstantTimeEqual(util.SHA256Hex(clientSecret), client.SecretHash) {
		util.WriteOAuthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}

	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		s.grantAuthorizationCode(w, r, client, r.PostForm.Get("code"), r.PostForm.Get("code_verifier"),
			r.PostForm.Get("redirect_uri"))
	case "refresh_token":
		s.grantRefreshToken(w, r, client, r.PostForm.Get("refresh_token"))
	default:
		util.WriteOAuthError(w, http.StatusBadRequest, "unsupported_grant_type",
			"grant_type must be authorization_code or refresh_token")
	}
}

func (s *Server) grantAuthorizationCode(w http.ResponseWriter, r *http.Request, client *store.Client, code, verifier, redirectURI string) {
	if code == "" || verifier == "" {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_request", "code and code_verifier are required")
		return
	}
	if len(verifier) < 43 || len(verifier) > 128 {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier has an invalid length")
		return
	}
	storedClient, paramsJSON, err := s.store.ConsumeCode(r.Context(), util.SHA256Hex(code))
	if err != nil {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid, expired or already used")
		return
	}
	if storedClient != client.ID {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code was issued to another client")
		return
	}
	var params authorizeParams
	if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "stored request is unreadable")
		return
	}
	if redirectURI == "" || redirectURI != params.RedirectURI {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
		return
	}
	if !pkceS256(verifier, params.CodeChallenge) {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match code_challenge")
		return
	}
	s.issueTokens(w, r, client)
}

func (s *Server) grantRefreshToken(w http.ResponseWriter, r *http.Request, client *store.Client, refresh string) {
	if refresh == "" {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}
	rec, err := s.store.LookupToken(r.Context(), store.KindRefresh, util.SHA256Hex(refresh))
	if err != nil {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid or expired")
		return
	}
	if rec.ClientID != client.ID {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token belongs to another client")
		return
	}
	// Extend, never rotate: the plaintext refresh token the client already
	// holds stays valid and is echoed back unchanged.
	if err := s.store.ExtendToken(r.Context(), store.KindRefresh, rec.Key,
		time.Now().Add(RefreshTokenTTL).Unix()); err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "could not extend refresh token")
		return
	}
	access, err := util.RandomToken(32)
	if err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue token")
		return
	}
	if err := s.store.InsertToken(r.Context(), store.Token{
		Kind:         store.KindAccess,
		Key:          util.SHA256Hex(access),
		ClientID:     client.ID,
		ConnectionID: rec.ConnectionID,
		Scopes:       rec.Scopes,
		Resource:     s.cfg.Resource,
		ExpiresAt:    time.Now().Add(AccessTokenTTL).Unix(),
	}); err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue token")
		return
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(AccessTokenTTL.Seconds()),
		"refresh_token": refresh, // same value, not a new one
		"scope":         rec.Scopes,
	})
}

func (s *Server) issueTokens(w http.ResponseWriter, r *http.Request, client *store.Client) {
	access, err := util.RandomToken(32)
	if err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue token")
		return
	}
	refresh, err := util.RandomToken(32)
	if err != nil {
		util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue token")
		return
	}
	// The connection id is derived from this link's fresh random refresh
	// token, never from anything the client chooses. Deriving it from the PKCE
	// verifier would let a second pairing that reuses a verifier inherit the
	// first connection's grants, which would break zero-permission start.
	connectionID := connectionIDFor(s.cfg.Issuer, util.SHA256Hex(refresh))
	now := time.Now()
	for _, t := range []store.Token{
		{Kind: store.KindAccess, Key: util.SHA256Hex(access), ClientID: client.ID, ConnectionID: connectionID,
			Scopes: scopeBridge, Resource: s.cfg.Resource, ExpiresAt: now.Add(AccessTokenTTL).Unix()},
		{Kind: store.KindRefresh, Key: util.SHA256Hex(refresh), ClientID: client.ID, ConnectionID: connectionID,
			Scopes: scopeBridge, Resource: s.cfg.Resource, ExpiresAt: now.Add(RefreshTokenTTL).Unix()},
	} {
		if err := s.store.InsertToken(r.Context(), t); err != nil {
			util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue token")
			return
		}
	}
	// A successful pairing clears the owner's throttle bucket.
	if ip, _ := util.ClientIP(r); ip != "" {
		s.forget(rateKey("authorize-ip", ip))
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(AccessTokenTTL.Seconds()),
		"refresh_token": refresh,
		"scope":         scopeBridge,
	})
}

// connectionIDFor derives a stable, non-secret connection id from a value only
// this server knows (docs/PROTOCOL.md §4.5).
func connectionIDFor(issuer, refreshKey string) string {
	h := util.SHA256Hex(issuer + "/" + refreshKey)
	return h[:32]
}

// ----------------------------------------------------------------- revoke

// HandleRevoke implements RFC 7009 revocation.
//
// The caller must authenticate as the client that owns the token: without
// that, anyone holding a leaked access token (30 minutes of validity, and it
// may appear in proxy logs or shell history) could silently unlink the owner.
func (s *Server) HandleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	util.NoStoreHeaders(w)

	ip, _ := util.ClientIP(r)
	if !s.allow(rateKey("revoke", ip), 10, time.Minute) {
		util.WriteOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable",
			"too many revocation requests from this address")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_request", "form-encoded body expected")
		return
	}
	token := r.PostForm.Get("token")
	if token == "" {
		util.WriteOAuthError(w, http.StatusBadRequest, "invalid_request", "token is required")
		return
	}
	clientID, clientSecret := clientCredentials(r)
	if clientID == "" {
		util.WriteOAuthError(w, http.StatusUnauthorized, "invalid_client", "client_id is required")
		return
	}
	client, err := s.store.GetClient(r.Context(), clientID)
	if err != nil {
		util.WriteOAuthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}
	if client.SecretHash != "" && !util.ConstantTimeEqual(util.SHA256Hex(clientSecret), client.SecretHash) {
		util.WriteOAuthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return
	}

	// Either kind of token identifies what to clean up, but only for the
	// client that authenticated.
	for _, kind := range []string{store.KindRefresh, store.KindAccess} {
		rec, err := s.store.LookupToken(r.Context(), kind, util.SHA256Hex(token))
		if err != nil {
			continue
		}
		if rec.ClientID != client.ID {
			util.WriteOAuthError(w, http.StatusBadRequest, "invalid_grant",
				"token does not belong to this client")
			return
		}
		if err := s.store.RevokeClient(r.Context(), rec.ClientID); err != nil {
			util.WriteOAuthError(w, http.StatusInternalServerError, "server_error", "revocation failed")
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	// RFC 7009: an unknown token is not an error.
	w.WriteHeader(http.StatusOK)
}

// ---------------------------------------------------------------- helpers

func clientCredentials(r *http.Request) (id, secret string) {
	if u, p, ok := r.BasicAuth(); ok {
		return u, p
	}
	return r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
}

func pkceS256(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return util.ConstantTimeEqual(computed, challenge)
}

func writeAuthorizeError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html lang="zh"><head><meta charset="utf-8">
<title>无法继续</title></head><body style="font-family:system-ui;max-width:34rem;margin:3rem auto;line-height:1.6">
<h1 style="font-size:1.2rem">无法继续</h1><p>%s</p><p style="color:#666">错误码：%s</p></body></html>`,
		html.EscapeString(desc), html.EscapeString(code))
}
