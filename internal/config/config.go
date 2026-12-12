// Package config parses runtime flags. Flags win over environment variables,
// which win over the defaults documented in docs/DATA.md §2.
package config

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is the fully validated runtime configuration.
type Config struct {
	Host          string
	Port          int
	Origin        string
	DataDir       string
	Password      string
	ApprovalWait  time.Duration
	DCRToken      string
	PairingWindow time.Duration
	Dashboard     string
	// NoNotify turns off the desktop notification that tells the owner an
	// approval is waiting. The panel still shows the card, so this only
	// removes the prompt to go and look.
	NoNotify    bool
	ShowVersion bool

	// Derived by Validate.
	Addr       string // listen address, "host:port"
	OriginHost string // hostname of Origin, lower-cased, no port
	Issuer     string // Origin without trailing slash
	Resource   string // Issuer + "/mcp"
	LocalOnly  bool   // no -origin given: OAuth metadata points at loopback
}

// Parse reads flags from args (without the program name).
func Parse(args []string) (*Config, error) {
	fs := flag.NewFlagSet("cyrene-bridge", flag.ContinueOnError)
	var c Config
	var approvalWait, pairingWindow int

	fs.StringVar(&c.Host, "host", envStr("CYRENE_BRIDGE_HOST", "127.0.0.1"),
		"bind address; keep it on loopback and let cloudflared dial in")
	fs.IntVar(&c.Port, "port", envInt("CYRENE_BRIDGE_PORT", 20130),
		"listen port (8080 and 3000 belong to the existing tunnel)")
	fs.StringVar(&c.Origin, "origin", envStr("CYRENE_BRIDGE_ORIGIN", ""),
		"public HTTPS origin, e.g. https://bridge.zzkaho.cloud; drives OAuth issuer, resource and the Host allowlist")
	fs.StringVar(&c.DataDir, "data-dir", envStr("CYRENE_BRIDGE_DATA_DIR", defaultDataDir()),
		"state directory (SQLite, trash, run logs, secret key)")
	fs.StringVar(&c.Password, "password", envStr("CYRENE_BRIDGE_PASSWORD", ""),
		"panel password; if empty, a random password is generated in <data-dir>/panel.password")
	fs.IntVar(&approvalWait, "approval-wait", envInt("CYRENE_BRIDGE_APPROVAL_WAIT", 15),
		"seconds to wait for an approval inside the same turn (0-45)")
	fs.StringVar(&c.DCRToken, "dcr-token", envStr("CYRENE_BRIDGE_DCR_TOKEN", ""),
		"optional RFC 7591 initial access token required by /oauth/register")
	fs.IntVar(&pairingWindow, "pairing-window", envInt("CYRENE_BRIDGE_PAIRING_WINDOW", 600),
		"seconds the pairing window stays open once opened from the panel")
	fs.StringVar(&c.Dashboard, "dashboard", envStr("CYRENE_BRIDGE_DASHBOARD", ""),
		"serve the panel from this directory instead of the embedded copy (development)")
	fs.BoolVar(&c.NoNotify, "no-notify", envBool("CYRENE_BRIDGE_NO_NOTIFY", false),
		"do not show a desktop notification when an approval is waiting")
	fs.BoolVar(&c.ShowVersion, "v", false, "print version and exit")
	fs.BoolVar(&c.ShowVersion, "version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	c.ApprovalWait = time.Duration(approvalWait) * time.Second
	c.PairingWindow = time.Duration(pairingWindow) * time.Second
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate checks the raw values and fills in the derived fields.
func (c *Config) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid -port %d", c.Port)
	}
	if c.ApprovalWait < 0 || c.ApprovalWait > 45*time.Second {
		return errors.New("-approval-wait must be between 0 and 45 seconds (Cloudflare read timeout is 125s)")
	}
	if c.PairingWindow < 30*time.Second || c.PairingWindow > time.Hour {
		return errors.New("-pairing-window must be between 30 and 3600 seconds")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("-data-dir must not be empty")
	}
	// The listener must stay on loopback. Real-client-IP detection reads
	// CF-Connecting-IP / X-Forwarded-For, and those headers are only trustworthy
	// because cloudflared overwrites them on its way back into 127.0.0.1. On a
	// LAN-reachable listener anyone could forge them, which would let a caller
	// make a pairing request look like it came from this machine
	// (docs/SECURITY.md §2.1).
	if ip := net.ParseIP(strings.TrimSpace(c.Host)); ip == nil || !ip.IsLoopback() {
		if !strings.EqualFold(strings.TrimSpace(c.Host), "localhost") {
			return fmt.Errorf("-host %q is not a loopback address; bind to 127.0.0.1 and let cloudflared dial in", c.Host)
		}
	}
	abs, err := filepath.Abs(c.DataDir)
	if err != nil {
		return fmt.Errorf("resolve -data-dir: %w", err)
	}
	c.DataDir = abs
	c.Addr = net.JoinHostPort(c.Host, strconv.Itoa(c.Port))

	origin := strings.TrimRight(strings.TrimSpace(c.Origin), "/")
	if origin == "" {
		c.LocalOnly = true
		origin = "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Port))
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("invalid -origin %q: expected scheme://host[:port] with no path", c.Origin)
	}
	if !c.LocalOnly && u.Scheme != "https" {
		return errors.New("-origin must use https for anything reachable from the internet")
	}
	c.Origin = origin
	c.OriginHost = strings.ToLower(u.Hostname())
	c.Issuer = origin
	c.Resource = origin + "/mcp"
	return nil
}

// HostAllowed is the DNS-rebinding guard described in docs/PROTOCOL.md §2.
// The go-sdk's own localhost protection is disabled (it would reject every
// tunnel callback with 403), so this is the only Host check in the process.
func (c *Config) HostAllowed(hostHeader string) bool {
	name, port := hostHeader, ""
	if h, p, err := net.SplitHostPort(strings.TrimSpace(hostHeader)); err == nil {
		name, port = h, p
	} else {
		name = strings.Trim(strings.TrimSpace(hostHeader), "[]")
	}
	name = strings.ToLower(name)
	switch name {
	case "127.0.0.1", "localhost", "::1":
		// Loopback names only count on the port we actually listen on,
		// otherwise any DNS name pointed at 127.0.0.1 would pass.
		return port == "" || port == strconv.Itoa(c.Port)
	}
	// The public origin host; cloudflared forwards it verbatim, and a port in
	// the Host header is irrelevant behind Cloudflare.
	return name == c.OriginHost
}

func defaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".cyrene-bridge"
	}
	return filepath.Join(home, ".cyrene-bridge")
}

func envStr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	if b, err := strconv.ParseBool(v); err == nil {
		return b
	}
	// An unparseable value is treated as true, not as the default. This switch
	// turns notifications off, so falling back to the default on a value the
	// owner typed as "yes" or "on" would leave notifications on while the
	// owner believed they were off.
	return true
}

func envInt(key string, def int) int {
	if v := envStr(key, ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
