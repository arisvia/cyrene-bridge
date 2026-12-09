package util

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIPAndLocality(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		wantIP     string
		wantProxy  bool
		wantLocal  bool
	}{
		{
			name:       "direct loopback",
			remoteAddr: "127.0.0.1:54321", wantIP: "127.0.0.1", wantLocal: true,
		},
		{
			name:       "direct ipv6 loopback",
			remoteAddr: "[::1]:54321", wantIP: "::1", wantLocal: true,
		},
		{
			name:       "direct lan address",
			remoteAddr: "192.168.1.20:54321", wantIP: "192.168.1.20",
		},
		{
			// cloudflared dials 127.0.0.1 but the request came from the
			// internet: the presence of the header makes it public.
			name:       "tunnel with CF-Connecting-IP",
			remoteAddr: "127.0.0.1:54321",
			headers:    map[string]string{"CF-Connecting-IP": "203.0.113.7"},
			wantIP:     "203.0.113.7", wantProxy: true,
		},
		{
			name:       "tunnel with X-Forwarded-For chain",
			remoteAddr: "127.0.0.1:54321",
			headers:    map[string]string{"X-Forwarded-For": "203.0.113.7, 10.0.0.1"},
			wantIP:     "203.0.113.7", wantProxy: true,
		},
		{
			// A forged loopback value in the header must still be public:
			// the header itself proves the request went through the tunnel.
			name:       "forged loopback in proxy header",
			remoteAddr: "127.0.0.1:54321",
			headers:    map[string]string{"CF-Connecting-IP": "127.0.0.1"},
			wantIP:     "127.0.0.1", wantProxy: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
			r.RemoteAddr = tc.remoteAddr
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			ip, viaProxy := ClientIP(r)
			if ip != tc.wantIP {
				t.Errorf("ClientIP = %q, want %q", ip, tc.wantIP)
			}
			if viaProxy != tc.wantProxy {
				t.Errorf("viaProxy = %v, want %v", viaProxy, tc.wantProxy)
			}
			if got := IsLocalRequest(r); got != tc.wantLocal {
				t.Errorf("IsLocalRequest = %v, want %v", got, tc.wantLocal)
			}
		})
	}
}

func TestSHA256Hex(t *testing.T) {
	// echo -n "" | sha256sum
	if got := SHA256Hex(""); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Errorf("SHA256Hex(\"\") = %q", got)
	}
	if SHA256Hex("a") == SHA256Hex("b") {
		t.Error("different inputs hashed to the same value")
	}
}

func TestConstantTimeEqual(t *testing.T) {
	if !ConstantTimeEqual("secret", "secret") {
		t.Error("equal strings reported as different")
	}
	if ConstantTimeEqual("secret", "secrez") {
		t.Error("different strings reported as equal")
	}
	if ConstantTimeEqual("secret", "secret-longer") {
		t.Error("different-length strings reported as equal")
	}
}

func TestRandomHexLength(t *testing.T) {
	for _, n := range []int{16, 24, 32} {
		v, err := RandomHex(n)
		if err != nil {
			t.Fatalf("RandomHex(%d): %v", n, err)
		}
		if len(v) != n*2 {
			t.Errorf("RandomHex(%d) length = %d, want %d", n, len(v), n*2)
		}
		if !isHexString(v) {
			t.Errorf("RandomHex(%d) = %q, not hex", n, v)
		}
	}
	a, _ := RandomHex(16)
	b, _ := RandomHex(16)
	if a == b {
		t.Error("two random values collided")
	}
}

func isHexString(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') {
			return false
		}
	}
	return s != ""
}
