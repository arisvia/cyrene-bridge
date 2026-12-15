// Command bridge is the Cyrene Bridge daemon: one binary that serves the MCP
// endpoint, the OAuth authorization server and the local panel on a single
// listener bound to loopback.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/mcpserver"
	"github.com/arisvia/cyrene-bridge/internal/notify"
	"github.com/arisvia/cyrene-bridge/internal/oauth"
	"github.com/arisvia/cyrene-bridge/internal/panel"
	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// version is stamped at build time with -ldflags "-X main.version=...".
var version = "0.1.0"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "cyrene-bridge:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Parse(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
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
	// A job the previous run left "running" can never complete: its process
	// tree went with that process. Marking them lost here keeps the panel
	// from showing a command as live when nothing is running, and keeps
	// command_status from reporting output that will never arrive.
	if n, err := st.MarkOrphanedJobsLost(ctx); err != nil {
		return fmt.Errorf("recover orphaned jobs: %w", err)
	} else if n > 0 {
		slog.Warn("jobs from a previous run were marked lost", "count", n)
	}
	defer st.Close()

	rtEnv, err := config.LoadRuntimeEnv(filepath.Join(cfg.DataDir, ".env"))
	if err != nil {
		return fmt.Errorf("load runtime .env: %w", err)
	}
	if rtEnv.SourceFile != "" {
		rtEnv.ApplyProcessPath()
		logger.Info("loaded runtime .env",
			"path", rtEnv.SourceFile,
			"vars", len(rtEnv.Vars),
			"path_prepend", len(rtEnv.PathPrepend),
			"path_append", len(rtEnv.PathAppend))
	}

	engine := policy.New(st)
	mcpSrv := mcpserver.New(cfg, st, engine, version)
	if len(rtEnv.Vars) > 0 {
		mcpSrv.SetRuntimeEnv(rtEnv.Vars)
	}
	oauthSrv := oauth.New(cfg, st)
	panelAuth, err := panel.NewAuth(cfg.DataDir, cfg.Password)
	if err != nil {
		return err
	}
	panelSrv := panel.New(cfg, st, panelAuth)
	// The tool layer tells the panel when something needs the owner, so an
	// approval card appears as soon as the request is created rather than at
	// the next poll.
	mcpSrv.SetPublisher(panelSrv.Events())
	// The panel's stop button ends a process tree, which the tool layer owns.
	panelSrv.SetJobControl(mcpSrv)
	// An approval created while the panel is in a background tab would wait
	// out its TTL with nobody looking, so a desktop notification says that a
	// decision is needed. -no-notify turns it off.
	mcpSrv.SetNotifier(notify.New(!cfg.NoNotify))

	mux := http.NewServeMux()

	// Discovery. Both well-known URLs are registered explicitly and must
	// answer 200 JSON: the platform takes the first URL that responds at all,
	// error responses included, so neither may fall through to the panel.
	//
	// The trailing-slash and /mcp-suffixed variants are aliases. The platform
	// documents that it appends well-known to the authorization server's path
	// when that server is not at the domain root; this server is at the root,
	// but answering the variants too costs nothing and turns a possible
	// "cannot discover configuration" failure into a normal discovery.
	asMeta := oauthSrv.HandleAuthorizationServerMetadata
	prmMeta := oauthSrv.HandleProtectedResourceMetadata
	for _, p := range []string{
		"/.well-known/oauth-authorization-server",
		"/.well-known/oauth-authorization-server/",
		"/.well-known/oauth-authorization-server/mcp",
		"/.well-known/openid-configuration",
		"/.well-known/openid-configuration/",
		"/.well-known/openid-configuration/mcp",
	} {
		mux.HandleFunc("GET "+p, asMeta)
	}
	for _, p := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/",
		"/.well-known/oauth-protected-resource/mcp",
	} {
		mux.HandleFunc("GET "+p, prmMeta)
	}

	// OAuth authorization server.
	mux.HandleFunc("POST /oauth/register", oauthSrv.HandleRegister)
	mux.HandleFunc("GET /oauth/authorize", oauthSrv.HandleAuthorize)
	mux.HandleFunc("POST /oauth/token", oauthSrv.HandleToken)
	mux.HandleFunc("POST /oauth/revoke", oauthSrv.HandleRevoke)

	// MCP. GET and DELETE are answered with 405 before authentication,
	// because the platform probes the optional GET stream and must not see a
	// 401 there (docs/PROTOCOL.md §1). The Host check is applied globally
	// below, so a rejected host never reaches token verification.
	mcpHandler := auth.RequireBearerToken(oauthSrv.VerifyAccessToken, &auth.RequireBearerTokenOptions{
		Scopes:              []string{"bridge"},
		ResourceMetadataURL: cfg.Issuer + "/.well-known/oauth-protected-resource",
	})(mcpSrv.Handler())
	mux.Handle("/mcp", postOnly(mcpHandler))

	// Panel API and the panel page itself. The page is served without a
	// session check because it contains no data; every /api/* route behind it
	// requires one.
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
	mux.HandleFunc("GET /favicon.ico", panel.ServeFavicon)
	mux.HandleFunc("GET /icon.png", panel.ServeIconPNG)
	mux.HandleFunc("GET /apple-touch-icon.png", panel.ServeIconPNG)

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
		Addr: cfg.Addr,
		// Host allowlist outermost, so a rebound host cannot reach any route;
		// then the shared response headers; then the routes.
		Handler:           hostAllowlist(cfg, securityHeaders(mux)),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      0, // tool calls may hold the response open for the approval window
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	go cleanupLoop(ctx, cfg, st, oauthSrv, panelAuth)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("cyrene-bridge listening",
			"addr", cfg.Addr, "origin", cfg.Origin, "data_dir", cfg.DataDir,
			"local_only", cfg.LocalOnly, "version", version)
		if cfg.Password == "" {
			// Otherwise the owner has no way to find the generated password.
			logger.Info("panel password file", "path", panelAuth.PasswordFile())
		}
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

	// Close SSE streams first: their handlers never return on their own, and
	// Shutdown waits for active requests, so an open panel tab would otherwise
	// hold shutdown open until the timeout and make the process exit non-zero.
	panelSrv.Events().Close()

	// Every command the bridge started is ended before the process exits. A
	// background build must not be left running against a bridge that is no
	// longer there to report it, and on Windows closing the job object is
	// what reaches the grandchildren.
	mcpSrv.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// A request that outlives the grace period is not a reason to report
		// a failed shutdown; force the connections closed and exit cleanly.
		logger.Warn("graceful shutdown timed out, closing connections", "err", err)
		_ = srv.Close()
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

// hostAllowlist rejects requests whose Host header is neither the configured
// public origin nor this listener's loopback address.
//
// It is applied to every path, not just /mcp: the panel and the OAuth
// endpoints need DNS-rebinding protection just as much, and /mcp alone is not
// enough because a rebound page could otherwise reach /api/* directly
// (docs/PROTOCOL.md §2, docs/SECURITY.md §1).
func hostAllowlist(cfg *config.Config, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !cfg.HostAllowed(r.Host) {
			util.WriteJSON(w, http.StatusMisdirectedRequest, map[string]string{
				"error":             "invalid_host",
				"error_description": "this Host header is not served by this bridge",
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

// cleanupLoop removes expired rows, stale rate-limit buckets and stale login
// throttles every 5 minutes (docs/PROTOCOL.md §4.7).
func cleanupLoop(ctx context.Context, cfg *config.Config, st *store.Store, oauthSrv *oauth.Server, panelAuth *panel.Auth) {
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
			// The store's cleanup deletes the job rows; the files those rows
			// pointed at are collected here. Without this a command's output
			// stays on disk forever, and a command's output can carry
			// anything the command printed.
			if n, err := mcpserver.CleanRunLogs(cfg.DataDir); err != nil {
				slog.Warn("run log cleanup failed", "err", err)
			} else if n > 0 {
				slog.Info("removed old command logs", "count", n)
			}
			oauthSrv.SweepRateLimits()
			panelAuth.SweepLogins()
		}
	}
}
