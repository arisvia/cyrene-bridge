package config

import (
	"errors"
	"flag"
	"path/filepath"
	"testing"
)

func TestHostAllowed(t *testing.T) {
	c := &Config{Port: 20130, OriginHost: "bridge.zzkaho.cloud"}
	cases := []struct {
		host string
		want bool
	}{
		{"bridge.zzkaho.cloud", true},
		{"BRIDGE.ZZKAHO.CLOUD", true},
		{"127.0.0.1:20130", true},
		{"localhost:20130", true},
		{"[::1]:20130", true},
		// A DNS name pointed at loopback must not pass on another port.
		{"127.0.0.1:8080", false},
		{"localhost:3000", false},
		{"evil.example.com", false},
		{"bridge.zzkaho.cloud.evil.example", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := c.HostAllowed(tc.host); got != tc.want {
			t.Errorf("HostAllowed(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestValidateDerivesOAuthURLs(t *testing.T) {
	c := &Config{
		Host: "127.0.0.1", Port: 20130, Origin: "https://bridge.zzkaho.cloud/",
		DataDir: t.TempDir(), PairingWindow: 600_000_000_000,
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if c.Issuer != "https://bridge.zzkaho.cloud" {
		t.Errorf("Issuer = %q", c.Issuer)
	}
	if c.Resource != "https://bridge.zzkaho.cloud/mcp" {
		t.Errorf("Resource = %q", c.Resource)
	}
	if c.OriginHost != "bridge.zzkaho.cloud" {
		t.Errorf("OriginHost = %q", c.OriginHost)
	}
	if c.LocalOnly {
		t.Error("LocalOnly should be false when -origin is given")
	}
}

func TestValidateRejectsInsecurePublicOrigin(t *testing.T) {
	c := &Config{
		Host: "127.0.0.1", Port: 20130, Origin: "http://bridge.zzkaho.cloud",
		DataDir: t.TempDir(), PairingWindow: 600_000_000_000,
	}
	if err := c.Validate(); err == nil {
		t.Fatal("expected an error for a plain-http public origin")
	}
}

func TestValidateLocalOnly(t *testing.T) {
	c := &Config{
		Host: "127.0.0.1", Port: 20130, DataDir: t.TempDir(), PairingWindow: 600_000_000_000,
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !c.LocalOnly {
		t.Error("LocalOnly should be true without -origin")
	}
	if c.Resource != "http://127.0.0.1:20130/mcp" {
		t.Errorf("Resource = %q", c.Resource)
	}
}

func TestValidateRejectsPathInOrigin(t *testing.T) {
	c := &Config{
		Host: "127.0.0.1", Port: 20130, Origin: "https://bridge.zzkaho.cloud/mcp",
		DataDir: t.TempDir(), PairingWindow: 600_000_000_000,
	}
	if err := c.Validate(); err == nil {
		t.Fatal("expected an error for an origin with a path")
	}
}

// The listener must stay on loopback: real-client-IP detection trusts
// CF-Connecting-IP / X-Forwarded-For, which is only safe because cloudflared
// overwrites them on its way back into 127.0.0.1.
func TestValidateRejectsNonLoopbackHost(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "192.168.1.10", "::", "example.com"} {
		c := &Config{
			Host: host, Port: 20130, DataDir: t.TempDir(), PairingWindow: 600_000_000_000,
		}
		if err := c.Validate(); err == nil {
			t.Errorf("-host %q was accepted; the listener must stay on loopback", host)
		}
	}
}

func TestValidateAcceptsLoopbackHosts(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1", "localhost", "127.0.0.2"} {
		c := &Config{
			Host: host, Port: 20130, DataDir: t.TempDir(), PairingWindow: 600_000_000_000,
		}
		if err := c.Validate(); err != nil {
			t.Errorf("-host %q was rejected: %v", host, err)
		}
	}
}

func TestParseDataDirAndFlags(t *testing.T) {
	dir := t.TempDir()
	c, err := Parse([]string{
		"-host", "127.0.0.1",
		"--port", "20135",
		"-data-dir", dir,
		"--origin", "https://bridge.example.com/",
		"-no-notify",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	wantDir, _ := filepath.Abs(dir)
	if c.DataDir != wantDir {
		t.Errorf("DataDir = %q, want %q", c.DataDir, wantDir)
	}
	if c.Port != 20135 || !c.NoNotify || c.Origin != "https://bridge.example.com" {
		t.Errorf("unexpected parsed config: %+v", c)
	}
}

func TestParseDataDirFromEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CYRENE_BRIDGE_DATA_DIR", dir)
	c, err := Parse(nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	wantDir, _ := filepath.Abs(dir)
	if c.DataDir != wantDir {
		t.Errorf("DataDir = %q, want %q", c.DataDir, wantDir)
	}
}

func TestParseVersionAndHelp(t *testing.T) {
	// -v should succeed even if an invalid env var is present.
	t.Setenv("CYRENE_BRIDGE_ORIGIN", "http://insecure.example.com")
	c, err := Parse([]string{"-v"})
	if err != nil {
		t.Fatalf("Parse(-v): %v", err)
	}
	if !c.ShowVersion {
		t.Fatal("expected ShowVersion to be true")
	}

	t.Setenv("CYRENE_BRIDGE_ORIGIN", "")
	_, err = Parse([]string{"-h"})
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("Parse(-h) err = %v, want flag.ErrHelp", err)
	}
}
