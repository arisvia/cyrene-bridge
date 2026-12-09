package panel

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/arisvia/cyrene-bridge/internal/config"
)

// ServePage writes the control panel. It prefers -dashboard for development
// and falls back to the copy embedded in the binary.
func ServePage(w http.ResponseWriter, _ *http.Request, cfg *config.Config) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy",
		"default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; "+
			"connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; object-src 'none'; base-uri 'self'")
	h.Set("Cache-Control", "no-store")
	if cfg.Dashboard != "" {
		path := filepath.Join(cfg.Dashboard, "index.html")
		data, err := os.ReadFile(path)
		if err != nil {
			// Silently serving the embedded page would make a wrong -dashboard
			// path, or an unbuilt frontend, look like a working one.
			slog.Error("cannot read the dashboard directory", "path", path, "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("<!doctype html><meta charset=\"utf-8\"><p>Cannot read the -dashboard directory; see the bridge log.</p>"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(panelHTML))
}
