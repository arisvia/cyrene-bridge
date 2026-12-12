package panel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExtensionBearerAuthAndCORS(t *testing.T) {
	h := newPanelHarness(t)
	handler := h.http.Config.Handler
	extOrigin := "chrome-extension://abcdefghijklmnopabcdefghijklmnop"

	// Preflight from a valid chrome-extension origin succeeds on loopback.
	req := httptest.NewRequest(http.MethodOptions, "/api/status", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("Origin", extOrigin)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != extOrigin {
		t.Fatalf("ACAO = %q, want %q", got, extOrigin)
	}

	// Preflight from an untrusted web origin is rejected.
	evilReq := httptest.NewRequest(http.MethodOptions, "/api/status", nil)
	evilReq.RemoteAddr = "127.0.0.1:50000"
	evilReq.Header.Set("Origin", "https://evil.example")
	evilRec := httptest.NewRecorder()
	handler.ServeHTTP(evilRec, evilReq)
	if evilRec.Code != http.StatusForbidden {
		t.Fatalf("evil preflight status = %d, want 403", evilRec.Code)
	}
	if got := evilRec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("evil preflight ACAO = %q, want empty", got)
	}

	// Login returns both session_token and csrf_token.
	loginBody, _ := json.Marshal(map[string]string{"password": "test-password"})
	loginReq := httptest.NewRequest(http.MethodPost, "/api/login", bytes.NewReader(loginBody))
	loginReq.RemoteAddr = "127.0.0.1:50000"
	loginReq.Header.Set("Origin", extOrigin)
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200", loginRec.Code)
	}
	var loginResp struct {
		OK           bool   `json:"ok"`
		SessionToken string `json:"session_token"`
		CSRFToken    string `json:"csrf_token"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	if !loginResp.OK || loginResp.SessionToken == "" || loginResp.CSRFToken == "" {
		t.Fatalf("incomplete login response: %+v", loginResp)
	}

	// Authenticated GET /api/status using Bearer token (no cookies).
	statusReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	statusReq.RemoteAddr = "127.0.0.1:50000"
	statusReq.Header.Set("Origin", extOrigin)
	statusReq.Header.Set("Authorization", "Bearer "+loginResp.SessionToken)
	statusRec := httptest.NewRecorder()
	handler.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status with bearer = %d, want 200: %s", statusRec.Code, statusRec.Body.String())
	}

	// Authenticated POST using Bearer + CSRF + chrome-extension Origin succeeds.
	openReq := httptest.NewRequest(http.MethodPost, "/api/pairing/open", bytes.NewReader([]byte("{}")))
	openReq.RemoteAddr = "127.0.0.1:50000"
	openReq.Header.Set("Origin", extOrigin)
	openReq.Header.Set("Authorization", "Bearer "+loginResp.SessionToken)
	openReq.Header.Set("X-CSRF-Token", loginResp.CSRFToken)
	openRec := httptest.NewRecorder()
	handler.ServeHTTP(openRec, openReq)
	if openRec.Code != http.StatusOK {
		t.Fatalf("pairing/open with extension origin = %d, want 200: %s", openRec.Code, openRec.Body.String())
	}

	// Malformed extension origin is rejected.
	badExtReq := httptest.NewRequest(http.MethodPost, "/api/pairing/close", bytes.NewReader([]byte("{}")))
	badExtReq.RemoteAddr = "127.0.0.1:50000"
	badExtReq.Header.Set("Origin", "chrome-extension://bad/path")
	badExtReq.Header.Set("Authorization", "Bearer "+loginResp.SessionToken)
	badExtReq.Header.Set("X-CSRF-Token", loginResp.CSRFToken)
	badExtRec := httptest.NewRecorder()
	handler.ServeHTTP(badExtRec, badExtReq)
	if badExtRec.Code != http.StatusForbidden {
		t.Fatalf("malformed extension origin status = %d, want 403", badExtRec.Code)
	}

	// Tunneled request carrying CF-Connecting-IP is still rejected even with chrome-extension Origin.
	remoteReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	remoteReq.RemoteAddr = "127.0.0.1:50000"
	remoteReq.Header.Set("CF-Connecting-IP", "203.0.113.10")
	remoteReq.Header.Set("Origin", extOrigin)
	remoteReq.Header.Set("Authorization", "Bearer "+loginResp.SessionToken)
	remoteRec := httptest.NewRecorder()
	handler.ServeHTTP(remoteRec, remoteReq)
	if remoteRec.Code != http.StatusUnauthorized {
		t.Fatalf("tunneled extension request status = %d, want 401", remoteRec.Code)
	}
}
