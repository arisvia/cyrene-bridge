// Command bridge is the Cyrene Bridge daemon: one binary that serves the MCP
// endpoint, the OAuth authorization server and the local panel on a single
// listener bound to loopback.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/mcpserver"
	"github.com/arisvia/cyrene-bridge/internal/oauth"
	"github.com/arisvia/cyrene-bridge/internal/panel"
	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// version is stamped at build time with -ldflags "-X main.version=...".
var version = "0.1.0-m1"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "cyrene-bridge:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Parse(os.Args[1:])
	if err != nil {
		return err
	}
	if cfg.ShowVersion {
		fmt.Println("cyrene-bridge", version)
		return nil
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	engine := policy.New(st)
	mcpSrv := mcpserver.New(cfg, st, engine, version)
	oauthSrv := oauth.New(cfg, st)
	panelSrv := panel.New(cfg, st)

	mux := http.NewServeMux()

	// Discovery. Both well-known URLs are registered explicitly and must
	// answer 200 JSON: the platform takes the first URL that responds at all,
	// error responses included, so neither may fall through to the panel.
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", oauthSrv.HandleAuthorizationServerMetadata)
	mux.HandleFunc("GET /.well-known/openid-configuration", oauthSrv.HandleAuthorizationServerMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", oauthSrv.HandleProtectedResourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", oauthSrv.HandleProtectedResourceMetadata)

	// OAuth authorization server.
	mux.HandleFunc("POST /oauth/register", oauthSrv.HandleRegister)
	mux.HandleFunc("GET /oauth/authorize", oauthSrv.HandleAuthorize)
	mux.HandleFunc("POST /oauth/token", oauthSrv.HandleToken)
	mux.HandleFunc("POST /oauth/revoke", oauthSrv.HandleRevoke)

	// MCP. The Host allowlist runs first so that a rejected host never even
	// reaches token verification; the bearer middleware sits inside it. GET
	// and DELETE are answered with 405 before authentication, because the
	// platform probes the optional GET stream and must not see a 401 there
	// (docs/PROTOCOL.md §1).
	mcpHandler := auth.RequireBearerToken(oauthSrv.VerifyAccessToken, &auth.RequireBearerTokenOptions{
		Scopes:              []string{"bridge"},
		ResourceMetadataURL: cfg.Issuer + "/.well-known/oauth-protected-resource",
	})(mcpSrv.Handler())
	mux.Handle("/mcp", mcpSrv.HostAllowlist(postOnly(mcpHandler)))

	// Panel API and the panel page itself.
	panelSrv.Register(mux)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if !util.IsLocalRequest(r) {
			util.WriteJSON(w, http.StatusUnauthorized, map[string]string{
				"error":   "local_only",
				"message": "The panel is only reachable from this machine.",
			})
			return
		}
		panel.ServePage(w, r, cfg)
	})
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	// Everything else: plain 404, never the panel HTML. A catch-all that
	// returned the panel would let a mistyped well-known URL resolve to
	// something the platform cannot parse.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		util.WriteJSON(w, http.StatusNotFound, map[string]string{
			"error":   "not_found",
			"message": "no such endpoint",
		})
	})

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           securityHeaders(mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      0, // tool calls may hold the response open for the approval window
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	go cleanupLoop(ctx, st, oauthSrv)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("cyrene-bridge listening",
			"addr", cfg.Addr, "origin", cfg.Origin, "data_dir", cfg.DataDir,
			"local_only", cfg.LocalOnly, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		logger.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// postOnly answers anything but POST with 405 before authentication. The MCP
// endpoint is a single POST endpoint; Gemini may probe the optional GET
// stream, and a 405 is the officially supported answer.
func postOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			util.WriteJSON(w, http.StatusMethodNotAllowed, map[string]string{
				"error":   "method_not_allowed",
				"message": "The MCP endpoint accepts POST only; there is no server-initiated stream.",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders applies the headers that are safe for every response. The
// stricter panel CSP is set where the HTML is served.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// cleanupLoop removes expired rows and stale rate-limit buckets every 5
// minutes (docs/PROTOCOL.md §4.7).
func cleanupLoop(ctx context.Context, st *store.Store, oauthSrv *oauth.Server) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := st.Cleanup(ctx); err != nil {
				slog.Warn("cleanup failed", "err", err)
			}
			oauthSrv.SweepRateLimits()
		}
	}
}
