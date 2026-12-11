// Package util holds the small shared helpers: randomness, hashing, JSON
// responses and real-client-IP resolution.
package util

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"strings"
)

// RandomHex returns n random bytes as lowercase hex.
func RandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// RandomToken returns n random bytes as unpadded base64url.
func RandomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// SHA256Hex is the only way secrets reach the database: access tokens,
// refresh tokens, authorization codes and pairing codes are all stored as
// SHA-256 hashes (docs/SECURITY.md §7).
func SHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeEqual compares two strings without leaking their contents
// through timing.
func ConstantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// WriteJSON writes v as a JSON response with no-store caching.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// WriteOAuthError writes an RFC 6749 style error body.
func WriteOAuthError(w http.ResponseWriter, status int, code, description string) {
	WriteJSON(w, status, map[string]string{
		"error":             code,
		"error_description": description,
	})
}

// NoStoreHeaders applies the headers every browser-facing page needs so that
// pairing pages never end up in a cache or a referrer chain.
func NoStoreHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store, max-age=0")
	h.Set("Pragma", "no-cache")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
}

// ClientIP returns the real client IP and whether the request came through a
// trusted proxy.
//
// Behind cloudflared the socket peer is always 127.0.0.1, so RemoteAddr alone
// cannot tell "my own browser" from "the internet". cloudflared overwrites
// CF-Connecting-IP / X-Forwarded-For, so their mere presence means the
// request arrived through the tunnel (docs/SECURITY.md §2.1).
//
// The returned address is always a syntactically valid IP: a header value that
// is not one is discarded, because the value is used as a rate-limit key and
// stored in the pairing log, and a caller able to put arbitrary strings there
// could otherwise bypass per-address limits and grow the limiter's map without
// bound.
func ClientIP(r *http.Request) (ip string, viaProxy bool) {
	if v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); v != "" {
		if parsed := net.ParseIP(v); parsed != nil {
			return parsed.String(), true
		}
		// A present-but-invalid header still proves the request came through
		// the proxy, so it stays "public"; only the address is unusable.
		return proxyUnknown, true
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		if i := strings.IndexByte(v, ','); i >= 0 {
			v = v[:i]
		}
		if parsed := net.ParseIP(strings.TrimSpace(v)); parsed != nil {
			return parsed.String(), true
		}
		return proxyUnknown, true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if parsed := net.ParseIP(host); parsed != nil {
		return parsed.String(), false
	}
	return "unknown", false
}

// proxyUnknown stands in for a proxy header that did not carry a usable
// address. It is a single bucket, so such requests share one rate limit.
const proxyUnknown = "proxy-unknown"

// IsLocalRequest reports whether the request really originated on this
// machine. Anything that carries proxy headers is treated as public, even
// though it arrives over loopback.
func IsLocalRequest(r *http.Request) bool {
	ip, viaProxy := ClientIP(r)
	if viaProxy {
		return false
	}
	parsed := net.ParseIP(ip)
	return parsed != nil && parsed.IsLoopback()
}

// TruncateUTF8 shortens s to at most n bytes without splitting a character.
//
// Three places were cutting at a byte offset and producing invalid UTF-8: a
// label in the handoff note, a name in the continuation prompt, and a cell in
// the audit export. A CJK name cut mid-character becomes bytes no decoder
// accepts, and in the note's case the next read_handoff then treats the file as
// binary and refuses it — the bridge would have made its own handoff unreadable.
func TruncateUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	// Walk back to a rune boundary: a continuation byte has its top two bits
	// set to 10, so any byte that is not one starts a character.
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}
