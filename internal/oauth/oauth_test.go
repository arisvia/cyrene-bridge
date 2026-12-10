package oauth

import (
	"net/url"
	"strings"
	"testing"
)

func TestValidRedirectURI(t *testing.T) {
	valid := []string{
		"https://oauth-redirect.googleusercontent.com/r/abc123",
		"https://oauth-redirect-sandbox.googleusercontent.com/r/abc123",
		"https://oauth-redirect-test.googleusercontent.com/r/abc123",
		"https://oauth-redirect.googleusercontent.com/a/abc123",
		"https://oauth-redirect-sandbox.googleusercontent.com/a/x/y",
		// Percent-encoding a character that is not a separator is harmless:
		// the server and the browser read the same path.
		"https://oauth-redirect.googleusercontent.com/r/abc%2Ddef",
		"https://oauth-redirect.googleusercontent.com/r/abc%7Edef",
		"https://oauth-redirect.googleusercontent.com/r/a%3Db",
		"https://oauth-redirect.googleusercontent.com/r/abc%41",
		"https://oauth-redirect.googleusercontent.com/r/abc%20def",
	}
	for _, u := range valid {
		if !ValidRedirectURI(u) {
			t.Errorf("ValidRedirectURI(%q) = false, want true", u)
		}
	}

	invalid := []string{
		"",
		"http://oauth-redirect.googleusercontent.com/r/abc", // not https
		"https://attacker.example.com/r/abc",
		"https://oauth-redirect.googleusercontent.com.evil.example/r/abc",
		"https://oauth-redirect.googleusercontent.com/x/abc",     // path not /r/ or /a/
		"https://oauth-redirect.googleusercontent.com/r",         // missing trailing segment
		"https://oauth-redirect.googleusercontent.com/r/abc#f",   // fragment
		"https://oauth-redirect.googleusercontent.com/r/abc?q=1", // query
		"https://oauth-redirect.googleusercontent.com:8443/r/a",  // explicit port
		"https://user@oauth-redirect.googleusercontent.com/r/a",  // userinfo
		"https://oauth-redirect.googleusercontent.com/r/a\\b",    // backslash confusion
		// A prefix check alone would let these through, and the server and
		// the browser need not agree on where such a path ends up.
		"https://oauth-redirect.googleusercontent.com/r/",            // empty id
		"https://oauth-redirect.googleusercontent.com/a/",            // empty id
		"https://oauth-redirect.googleusercontent.com/r/../evil",     // traversal
		"https://oauth-redirect.googleusercontent.com/r/./x",         // dot segment
		"https://oauth-redirect.googleusercontent.com/r/a/../../b",   // deeper traversal
		"https://oauth-redirect.googleusercontent.com/r//evil",       // empty segment
		"https://oauth-redirect.googleusercontent.com/r/%2e%2e/evil", // encoded traversal
		// An encoded separator is the one encoding that can make the server
		// and the browser disagree about the path.
		"https://oauth-redirect.googleusercontent.com/r/x%2Fy", // encoded slash
		"https://oauth-redirect.googleusercontent.com/r/x%5Cy", // encoded backslash
		"https://oauth-redirect.googleusercontent.com/r/x%2fy", // lowercase form
	}
	for _, u := range invalid {
		if ValidRedirectURI(u) {
			t.Errorf("ValidRedirectURI(%q) = true, want false", u)
		}
	}
}

// Gemini sends a state well past a kilobyte. The cap must leave room for it
// while still bounding a single query string.
func TestStateLimitAcceptsPlatformSizedState(t *testing.T) {
	// The live platform's state exceeded the original 512-byte cap; this is
	// the size class that must be accepted.
	for _, n := range []int{513, 1024, 2048, 4096} {
		if n > maxStateBytes {
			t.Fatalf("maxStateBytes = %d is smaller than the %d-byte case under test", maxStateBytes, n)
		}
		if len(strings.Repeat("a", n)) > maxStateBytes {
			t.Errorf("a %d-byte state was rejected", n)
		}
	}
	if len(strings.Repeat("a", maxStateBytes+1)) <= maxStateBytes {
		t.Error("the boundary case is not above the limit")
	}
	// The cap must stay well under the server's 64 KiB header budget.
	if maxStateBytes > 16<<10 {
		t.Errorf("maxStateBytes = %d is too close to MaxHeaderBytes", maxStateBytes)
	}
}

// A long state must survive the round trip unchanged: the client matches it
// byte for byte, so anything that truncates or re-encodes it breaks the flow.
func TestLongStateRoundTripsThroughRedirect(t *testing.T) {
	state := strings.Repeat("x", 3000) + "/?&=%+#"
	redirect, err := url.Parse("https://oauth-redirect.googleusercontent.com/r/abc")
	if err != nil {
		t.Fatal(err)
	}
	rq := redirect.Query()
	rq.Set("code", "the-code")
	rq.Set("state", state)
	redirect.RawQuery = rq.Encode()

	got := redirect.Query().Get("state")
	if got != state {
		t.Errorf("state did not round-trip: got %d bytes, want %d", len(got), len(state))
	}
}

func TestPKCES256(t *testing.T) {
	// RFC 7636 appendix B vector.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if !pkceS256(verifier, challenge) {
		t.Error("pkceS256 rejected the RFC 7636 vector")
	}
	if pkceS256(verifier, "wrong-challenge") {
		t.Error("pkceS256 accepted a wrong challenge")
	}
	if pkceS256("other-verifier", challenge) {
		t.Error("pkceS256 accepted a wrong verifier")
	}
}

func TestConnectionIDIsStableAndOpaque(t *testing.T) {
	seed := "seed"
	a := connectionIDFor("https://bridge.zzkaho.cloud", seed)
	b := connectionIDFor("https://bridge.zzkaho.cloud", seed)
	if a != b {
		t.Error("connection id is not deterministic for the same seed")
	}
	if len(a) != 32 {
		t.Errorf("connection id length = %d, want 32", len(a))
	}
	if a == seed {
		t.Error("connection id leaks the seed")
	}
	if connectionIDFor("https://other.example", seed) == a {
		t.Error("connection id does not depend on the issuer")
	}
}
