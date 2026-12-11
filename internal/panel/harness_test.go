package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/store"
)

func nowUnix() int64 { return time.Now().Unix() }

// panelHarness is a panel served over a real listener, signed in.
//
// The correctness review found that internal/panel had no test that built a
// panel at all, so every route had zero coverage — including allow_similar,
// which is a persisted widening of what runs without a card. The routes are
// exercised through the same middleware a real request passes.
type panelHarness struct {
	srv   *Server
	store *store.Store
	http  *httptest.Server
	// token and csrf are the session a signed-in panel holds.
	token string
	csrf  string
	// wsPath is the registered workspace's directory, for tests that read or
	// write its files directly.
	wsPath string
}

// newPanelHarness builds a panel with one workspace and one connection.
func newPanelHarness(t *testing.T) *panelHarness {
	t.Helper()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "state")
	wsPath := filepath.Join(dir, "proj")
	if err := os.MkdirAll(wsPath, 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.AddWorkspace(context.Background(), "proj", wsPath, true); err != nil {
		t.Fatal(err)
	}

	auth, err := NewAuth(dataDir, "test-password")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(&config.Config{DataDir: dataDir}, st, auth)

	mux := http.NewServeMux()
	srv.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	// The origin check accepts only the port the panel believes it listens on,
	// so the config has to name the port httptest actually bound rather than a
	// fixed one.
	_, port, err := net.SplitHostPort(ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	srv.cfg.Port = n

	h := &panelHarness{srv: srv, store: st, http: ts, wsPath: wsPath}
	h.signIn(t)
	return h
}

// signIn performs the login the panel's own page performs, and keeps the
// cookies a browser would keep.
func (h *panelHarness) signIn(t *testing.T) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"password": "test-password"})
	req, err := http.NewRequest(http.MethodPost, h.http.URL+"/api/login", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	// The panel refuses anything that did not originate on this machine, and
	// a loopback request with no proxy headers is what that means here.
	req.Header.Set("Origin", h.http.URL)
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("login failed: %d %s", resp.StatusCode, raw)
	}
	var out struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	h.csrf = out.CSRF
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie {
			h.token = c.Value
		}
	}
	if h.token == "" || h.csrf == "" {
		t.Fatal("login returned no session or no CSRF token")
	}
}

// do makes a request the way the panel's own page does: with the session
// cookie, the CSRF header and an exact same-origin Origin on writes.
func (h *panelHarness) do(t *testing.T, method, path string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if h.token != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: h.token})
	}
	if h.csrf != "" {
		req.Header.Set(csrfHeader, h.csrf)
	}
	req.Header.Set("Origin", h.http.URL)

	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp, out
}

// raw makes a request with no session at all, to check what an unauthenticated
// caller reaches.
func (h *panelHarness) raw(t *testing.T, method, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, h.http.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// getResponse is a GET with the panel's session, with the body already read.
// The export is a download rather than JSON, so the caller needs the bytes
// and the headers rather than a decoded object.
func (h *panelHarness) getResponse(t *testing.T, path string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.http.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if h.token != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: h.token})
	}
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

// getWithoutSession is a GET with no cookies at all.
func (h *panelHarness) getWithoutSession(t *testing.T, path string) int {
	t.Helper()
	resp := h.raw(t, http.MethodGet, path)
	return resp.StatusCode
}

// getProxied is a GET carrying a proxy header, so the request looks like it
// came through the tunnel rather than from this machine.
func (h *panelHarness) getProxied(t *testing.T, path string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.http.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if h.token != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: h.token})
	}
	req.Header.Set("CF-Connecting-IP", "203.0.113.7")
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// doWith makes a POST with the headers the caller chooses, so a negative case
// can drop the session, the CSRF token or the Origin one at a time.
func (h *panelHarness) doWith(t *testing.T, path string, body any, mutate func(*http.Request)) (*http.Response, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, h.http.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: h.token})
	req.Header.Set(csrfHeader, h.csrf)
	req.Header.Set("Origin", h.http.URL)
	mutate(req)

	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	read, _ := io.ReadAll(resp.Body)
	if len(read) > 0 {
		_ = json.Unmarshal(read, &out)
	}
	return resp, out
}

// doNoSession drops the session cookie.
func (h *panelHarness) doNoSession(t *testing.T, _, path string, body any) (*http.Response, map[string]any) {
	t.Helper()
	return h.doWith(t, path, body, func(r *http.Request) {
		r.Header.Del("Cookie")
	})
}

// doNoCSRF drops the CSRF header.
func (h *panelHarness) doNoCSRF(t *testing.T, _, path string, body any) (*http.Response, map[string]any) {
	t.Helper()
	return h.doWith(t, path, body, func(r *http.Request) {
		r.Header.Del(csrfHeader)
	})
}

// doOtherOrigin sends a cross-site Origin.
func (h *panelHarness) doOtherOrigin(t *testing.T, _, path string, body any) (*http.Response, map[string]any) {
	t.Helper()
	return h.doWith(t, path, body, func(r *http.Request) {
		r.Header.Set("Origin", "http://evil.example")
	})
}

// doProxied adds a proxy header, so the request looks like it came through
// the tunnel.
func (h *panelHarness) doProxied(t *testing.T, _, path string, body any) (*http.Response, map[string]any) {
	t.Helper()
	return h.doWith(t, path, body, func(r *http.Request) {
		r.Header.Set("CF-Connecting-IP", "203.0.113.7")
	})
}

// grant gives a connection a permission, the way the panel's grid does.
func (h *panelHarness) grant(t *testing.T, conn, ws, perm, decision string) {
	t.Helper()
	resp, out := h.do(t, http.MethodPost, "/api/policies/grant", map[string]string{
		"connection_id": conn, "workspace_id": ws,
		"permission": perm, "decision": decision,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grant %s=%s: %d %v", perm, decision, resp.StatusCode, out)
	}
}

// insertApproval stores a pending request the way the tool layer does.
func (h *panelHarness) insertApproval(t *testing.T, a store.Approval) {
	t.Helper()
	if a.Status == "" {
		a.Status = store.ApprovalPending
	}
	if a.AllowOptions == nil {
		a.AllowOptions = []string{store.ApprovalAllowOnce, store.ApprovalDeny}
	}
	if a.Payload == "" {
		a.Payload = "{}"
	}
	if a.Targets == nil {
		a.Targets = []string{"."}
	}
	if a.CreatedAt == 0 {
		a.CreatedAt = nowUnix()
	}
	if a.ExpiresAt == 0 {
		a.ExpiresAt = nowUnix() + 300
	}
	if a.PolicyRevision == 0 {
		a.PolicyRevision = 1
	}
	if err := h.store.InsertApproval(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

// bytesReader wraps a JSON body for a hand-built request.
func bytesReader(s string) io.Reader { return bytes.NewReader([]byte(s)) }
