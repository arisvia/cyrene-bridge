package panel

import (
	"errors"
	"net/http"
	"strings"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
)

func (p *Server) handleEnvList(w http.ResponseWriter, r *http.Request) {
	vars, err := p.store.ListEnvVars(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "environment variables unreadable")
		return
	}
	if vars == nil {
		vars = []store.MaskedEnvVar{}
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"vars": vars})
}

func (p *Server) handleEnvSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope string `json:"scope"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if !decode(w, r, &body) {
		return
	}
	body.Scope = strings.TrimSpace(body.Scope)
	body.Key = strings.TrimSpace(body.Key)
	if body.Key == "" {
		fail(w, http.StatusBadRequest, "bad_request", "key is required")
		return
	}
	if body.Value == "" {
		fail(w, http.StatusBadRequest, "bad_request", "value is required")
		return
	}
	masked, err := p.store.SetEnvVar(r.Context(), body.Scope, body.Key, body.Value)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid_env", err.Error())
		return
	}
	p.events.Publish("env_updated", map[string]any{
		"scope": masked.Scope,
		"key":   masked.Key,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "var": masked})
}

func (p *Server) handleEnvDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope string `json:"scope"`
		Key   string `json:"key"`
	}
	if !decode(w, r, &body) {
		return
	}
	body.Scope = strings.TrimSpace(body.Scope)
	body.Key = strings.TrimSpace(body.Key)
	if body.Key == "" {
		fail(w, http.StatusBadRequest, "bad_request", "key is required")
		return
	}
	if err := p.store.DeleteEnvVar(r.Context(), body.Scope, body.Key); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			fail(w, http.StatusNotFound, "not_found", "environment variable not found")
			return
		}
		fail(w, http.StatusInternalServerError, "unavailable", "could not delete environment variable")
		return
	}
	p.events.Publish("env_updated", map[string]any{
		"scope": body.Scope,
		"key":   body.Key,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
