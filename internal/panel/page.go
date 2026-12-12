package panel

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/util"
)

// ServePage responds to local GET / requests. Cyrene Bridge runs as a pure
// backend daemon managed by the browser extension; -dashboard remains supported
// for local static page development.
func ServePage(w http.ResponseWriter, _ *http.Request, cfg *config.Config) {
	if cfg.Dashboard != "" {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; "+
				"connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; object-src 'none'; base-uri 'self'")
		h.Set("Cache-Control", "no-store")
		path := filepath.Join(cfg.Dashboard, "index.html")
		data, err := os.ReadFile(path)
		if err != nil {
			slog.Error("cannot read the dashboard directory", "path", path, "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("<!doctype html><meta charset=\"utf-8\"><p>Cannot read the -dashboard directory; see the bridge log.</p>"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"service": "cyrene-bridge",
		"mode":    "backend",
		"ui":      "browser-extension",
		"hint":    "Load the Cyrene Bridge extension from the extension/ folder in Chrome or Edge to manage this bridge.",
	})
}
