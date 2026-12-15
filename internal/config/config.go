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
	registerFlags(fs, &c, &approvalWait, &pairingWindow)

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if c.ShowVersion {
		return &c, nil
	}
	if strings.TrimSpace(c.DataDir) == "" {
		c.DataDir = defaultDataDir()
	}
	c.ApprovalWait = time.Duration(approvalWait) * time.Second
	c.PairingWindow = time.Duration(pairingWindow) * time.Second
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func registerFlags(fs *flag.FlagSet, c *Config, approvalWait, pairingWindow *int) {
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "Cyrene Bridge - Local MCP bridge for Gemini web with OAuth 2.1 and approval panel\n\n")
		fmt.Fprintf(out, "Usage:\n  %s [flags]\n\n", filepath.Base(os.Args[0]))
		fmt.Fprintf(out, "Server Flags:\n")
		fmt.Fprintf(out, "  -host string\n    \tLoopback address to bind (default %q, env: CYRENE_BRIDGE_HOST)\n", envStr("CYRENE_BRIDGE_HOST", "127.0.0.1"))
		fmt.Fprintf(out, "  -port int\n    \tPort to bind (default %d, env: CYRENE_BRIDGE_PORT)\n", envInt("CYRENE_BRIDGE_PORT", 20130))
		fmt.Fprintf(out, "  -origin string\n    \tPublic HTTPS origin for OAuth issuer and Host allowlist (env: CYRENE_BRIDGE_ORIGIN)\n")
		fmt.Fprintf(out, "  -data-dir string\n    \tData directory for SQLite, trash, run logs and secrets (default ~/.cyrene-bridge, env: CYRENE_BRIDGE_DATA_DIR)\n\n")
		fmt.Fprintf(out, "Security & Auth Flags:\n")
		fmt.Fprintf(out, "  -password string\n    \tPanel password override; empty generates <data-dir>/panel.password (env: CYRENE_BRIDGE_PASSWORD)\n")
		fmt.Fprintf(out, "  -dcr-token string\n    \tOptional RFC 7591 initial access token for /oauth/register (env: CYRENE_BRIDGE_DCR_TOKEN)\n")
		fmt.Fprintf(out, "  -approval-wait int\n    \tSeconds to wait for approval in the same turn, 0-45 (default %d, env: CYRENE_BRIDGE_APPROVAL_WAIT)\n", envInt("CYRENE_BRIDGE_APPROVAL_WAIT", 15))
		fmt.Fprintf(out, "  -pairing-window int\n    \tSeconds the pairing window stays open, 30-3600 (default %d, env: CYRENE_BRIDGE_PAIRING_WINDOW)\n\n", envInt("CYRENE_BRIDGE_PAIRING_WINDOW", 600))
		fmt.Fprintf(out, "Runtime Flags:\n")
		fmt.Fprintf(out, "  -dashboard string\n    \tLocal panel directory for dev mode (empty=use embedded, env: CYRENE_BRIDGE_DASHBOARD)\n")
		fmt.Fprintf(out, "  -no-notify\n    \tDisable desktop notifications for pending approvals (env: CYRENE_BRIDGE_NO_NOTIFY)\n\n")
		fmt.Fprintf(out, "General Flags:\n")
		fmt.Fprintf(out, "  -v, -version\n    \tPrint version and exit\n")
		fmt.Fprintf(out, "  -h, -help\n    \tShow this help message\n")
	}

	fs.StringVar(&c.Host, "host", envStr("CYRENE_BRIDGE_HOST", "127.0.0.1"), "Loopback address to bind (env: CYRENE_BRIDGE_HOST)")
	fs.IntVar(&c.Port, "port", envInt("CYRENE_BRIDGE_PORT", 20130), "Port to bind (env: CYRENE_BRIDGE_PORT)")
	fs.StringVar(&c.Origin, "origin", envStr("CYRENE_BRIDGE_ORIGIN", ""), "Public HTTPS origin for OAuth issuer and Host allowlist (env: CYRENE_BRIDGE_ORIGIN)")
	fs.StringVar(&c.DataDir, "data-dir", envStr("CYRENE_BRIDGE_DATA_DIR", ""), "Data directory for SQLite, trash, run logs and secrets (default ~/.cyrene-bridge, env: CYRENE_BRIDGE_DATA_DIR)")
	fs.StringVar(&c.Password, "password", envStr("CYRENE_BRIDGE_PASSWORD", ""), "Panel password override (env: CYRENE_BRIDGE_PASSWORD)")
	fs.IntVar(approvalWait, "approval-wait", envInt("CYRENE_BRIDGE_APPROVAL_WAIT", 15), "Seconds to wait for approval in the same turn, 0-45 (env: CYRENE_BRIDGE_APPROVAL_WAIT)")
	fs.StringVar(&c.DCRToken, "dcr-token", envStr("CYRENE_BRIDGE_DCR_TOKEN", ""), "Optional RFC 7591 initial access token for /oauth/register (env: CYRENE_BRIDGE_DCR_TOKEN)")
	fs.IntVar(pairingWindow, "pairing-window", envInt("CYRENE_BRIDGE_PAIRING_WINDOW", 600), "Seconds the pairing window stays open, 30-3600 (env: CYRENE_BRIDGE_PAIRING_WINDOW)")
	fs.StringVar(&c.Dashboard, "dashboard", envStr("CYRENE_BRIDGE_DASHBOARD", ""), "Local panel directory for dev mode (env: CYRENE_BRIDGE_DASHBOARD)")
	fs.BoolVar(&c.NoNotify, "no-notify", envBool("CYRENE_BRIDGE_NO_NOTIFY", false), "Disable desktop notifications for pending approvals (env: CYRENE_BRIDGE_NO_NOTIFY)")
	fs.BoolVar(&c.ShowVersion, "v", false, "Print version and exit")
	fs.BoolVar(&c.ShowVersion, "version", false, "Print version and exit")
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
	c.DataDir = expandHomeDir(strings.TrimSpace(c.DataDir))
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

func expandHomeDir(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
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
