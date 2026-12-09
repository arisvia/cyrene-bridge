package panel

import (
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
		if data, err := os.ReadFile(path); err == nil {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(panelHTML))
}
