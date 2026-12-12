package panel

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/util"
	"golang.org/x/crypto/argon2"
)

// Panel session parameters. "Being on loopback" is not authentication: any
// local process, and through DNS rebinding any web page, can reach the panel.
// Every route therefore requires a session established with the panel password
// (docs/SECURITY.md §6).
const (
	sessionCookie   = "cyrene_bridge_session"
	csrfCookie      = "cyrene_bridge_csrf"
	csrfHeader      = "X-CSRF-Token"
	sessionTTL      = 12 * time.Hour
	argonTime       = 3
	argonMemory     = 64 * 1024 // 64 MiB
	argonThreads    = 4
	argonKeyLen     = 32
	passwordFile    = "panel.password"
	secretKeyFile   = "secret.key"
	lockoutBase     = 2 * time.Second
	lockoutMax      = 15 * time.Minute
	maxSessionBytes = 512
	// loginStateTTL is how long an idle address is remembered. It only bounds
	// memory; the failure count itself is never reset by the passage of time.
	loginStateTTL = 24 * time.Hour
)

// Auth owns the panel password, the HMAC session key and login throttling.
type Auth struct {
	dataDir string

	mu          sync.RWMutex
	passwordSet bool
	salt        []byte
	hash        []byte
	key         []byte

	// loginFailures counts consecutive failed attempts per client IP for
	// exponential backoff: the Nth failure from one address costs
	// lockoutBase * 2^(N-1), capped at lockoutMax.
	loginMu       sync.Mutex
	loginFailures map[string]*loginState
}

type loginState struct {
	failures    int
	lockedUntil time.Time
	lastFailure time.Time
}

// NewAuth loads or creates the panel credentials in dataDir.
//
// If a password was given on the command line it is hashed and stored; the
// plaintext is never written to disk. Otherwise a random password is generated
// and written to <dataDir>/panel.password so the owner can read it once.
func NewAuth(dataDir, password string) (*Auth, error) {
	a := &Auth{dataDir: dataDir, loginFailures: make(map[string]*loginState)}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	key, err := loadOrCreateKey(filepath.Join(dataDir, secretKeyFile))
	if err != nil {
		return nil, err
	}
	a.key = key

	if password != "" {
		if err := a.setPassword(password); err != nil {
			return nil, err
		}
		return a, nil
	}

	// Prefer an already generated password over making a new one on restart.
	if data, err := os.ReadFile(filepath.Join(dataDir, passwordFile)); err == nil {
		if pw := strings.TrimSpace(string(data)); pw != "" {
			if err := a.setPassword(pw); err != nil {
				return nil, err
			}
			return a, nil
		}
	}
	generated, err := util.RandomToken(24)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, passwordFile)
	if err := os.WriteFile(path, []byte(generated+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("write panel password: %w", err)
	}
	// 0o600 means nothing on Windows, and a permissive umask can widen it on
	// POSIX: this file is the panel password in plaintext.
	if err := util.RestrictToCurrentUser(path); err != nil {
		return nil, fmt.Errorf("secure panel password file: %w", err)
	}
	if err := a.setPassword(generated); err != nil {
		return nil, err
	}
	return a, nil
}

// PasswordFile is where a generated password is written, for the owner's eyes.
func (a *Auth) PasswordFile() string { return filepath.Join(a.dataDir, passwordFile) }

func (a *Auth) setPassword(pw string) error {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	hash := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.salt, a.hash, a.passwordSet = salt, hash, true
	return nil
}

func (a *Auth) verifyPassword(pw string) bool {
	a.mu.RLock()
	salt, want, ok := a.salt, a.hash, a.passwordSet
	a.mu.RUnlock()
	if !ok {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return hmac.Equal(got, want)
}

func loadOrCreateKey(path string) ([]byte, error) {
	if data, err := os.ReadFile(path); err == nil && len(data) >= 32 {
		// An existing key may predate the ACL tightening; secure it again.
		if err := util.RestrictToCurrentUser(path); err != nil {
			return nil, fmt.Errorf("secure secret key: %w", err)
		}
		return data[:32], nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, fmt.Errorf("write secret key: %w", err)
	}
	// This key signs panel sessions: anyone who can read it can mint one.
	if err := util.RestrictToCurrentUser(path); err != nil {
		return nil, fmt.Errorf("secure secret key: %w", err)
	}
	return key, nil
}

// sessionToken is a signed, self-contained token: "issuedAt.nonce.sig".
func (a *Auth) sessionToken() (token string, csrf string, err error) {
	nonce, err := util.RandomToken(16)
	if err != nil {
		return "", "", err
	}
	csrf, err = util.RandomToken(16)
	if err != nil {
		return "", "", err
	}
	issued := strconv.FormatInt(time.Now().Unix(), 10)
	payload := issued + "." + nonce + "." + csrf
	return payload + "." + a.sign(payload), csrf, nil
}

func (a *Auth) sign(payload string) string {
	a.mu.RLock()
	key := a.key
	a.mu.RUnlock()
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// validateSession checks the signature, the age and returns the bound CSRF
// token. A tampered or expired token is rejected.
func (a *Auth) validateSession(token string) (csrf string, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || len(token) > maxSessionBytes {
		return "", false
	}
	payload := strings.Join(parts[:3], ".")
	if !hmac.Equal([]byte(a.sign(payload)), []byte(parts[3])) {
		return "", false
	}
	issued, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return "", false
	}
	age := time.Since(time.Unix(issued, 0))
	if age < 0 || age > sessionTTL {
		return "", false
	}
	return parts[2], true
}

// ---------------------------------------------------------------- throttle

// loginAllowed reports whether this address may attempt a login now, and how
// long to wait otherwise.
//
// The failure count is cumulative and never resets on its own: a window that
// lapses no longer wipes the count, because that would let an attacker retry
// forever at a few guesses per window, which is no protection at all for a
// weak -password. The count is cleared only by a successful sign-in.
func (a *Auth) loginAllowed(ip string) (bool, time.Duration) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	now := time.Now()
	st, ok := a.loginFailures[ip]
	if !ok {
		return true, 0
	}
	if now.Before(st.lockedUntil) {
		return false, st.lockedUntil.Sub(now)
	}
	return true, 0
}

// recordLoginFailure applies exponential backoff: the Nth consecutive failure
// from one address costs lockoutBase * 2^(N-1), capped at lockoutMax.
func (a *Auth) recordLoginFailure(ip string) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	now := time.Now()
	st, ok := a.loginFailures[ip]
	if !ok {
		st = &loginState{}
		a.loginFailures[ip] = st
	}
	st.failures++
	st.lastFailure = now
	st.lockedUntil = now.Add(lockoutFor(st.failures))
}

// lockoutFor returns the wait after n consecutive failures.
func lockoutFor(n int) time.Duration {
	shift := n - 1
	if shift < 0 {
		shift = 0
	}
	d := lockoutBase * time.Duration(1<<shift)
	if d > lockoutMax || d <= 0 {
		return lockoutMax
	}
	return d
}

// clearLoginFailures forgets an address after a successful login.
func (a *Auth) clearLoginFailures(ip string) {
	a.loginMu.Lock()
	delete(a.loginFailures, ip)
	a.loginMu.Unlock()
}

// SweepLogins drops entries for addresses that have been quiet for a day.
func (a *Auth) SweepLogins() {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	cutoff := time.Now().Add(-loginStateTTL)
	for ip, st := range a.loginFailures {
		if st.lastFailure.Before(cutoff) {
			delete(a.loginFailures, ip)
		}
	}
}

func (a *Auth) setSessionCookies(w http.ResponseWriter, token, csrf string) {
	secure := false // the panel is plain HTTP on loopback
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	// Readable by the page's own script on purpose: the panel echoes it back
	// in a header on every write, which a cross-site page cannot do.
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookie,
		Value:    csrf,
		Path:     "/",
		HttpOnly: false,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

func clearSessionCookies(w http.ResponseWriter) {
	for _, name := range []string{sessionCookie, csrfCookie} {
		http.SetCookie(w, &http.Cookie{
			Name: name, Value: "", Path: "/", HttpOnly: name == sessionCookie,
			SameSite: http.SameSiteLaxMode, MaxAge: -1,
		})
	}
}

// errNoSession is returned when a request carries no valid session.
var errNoSession = errors.New("no valid panel session")

// sessionFromRequest returns the CSRF token bound to the request's session.
// Browser extensions authenticate with Authorization: Bearer <session_token>
// to avoid cross-site SameSite cookie restrictions on loopback; web callers
// continue to use the HttpOnly session cookie.
func (a *Auth) sessionFromRequest(r *http.Request) (csrf string, err error) {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		if csrf, ok := a.validateSession(strings.TrimSpace(authz[7:])); ok {
			return csrf, nil
		}
		return "", errNoSession
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return "", errNoSession
	}
	csrf, ok := a.validateSession(c.Value)
	if !ok {
		return "", errNoSession
	}
	return csrf, nil
}
