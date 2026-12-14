package panel

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/arisvia/cyrene-bridge/internal/workspace"
)

func (p *Server) handleTrashList(w http.ResponseWriter, r *http.Request) {
	wsID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	var (
		entries []store.TrashEntry
		err     error
	)
	if wsID != "" {
		entries, err = p.store.ListTrash(r.Context(), wsID)
	} else {
		entries, err = p.store.ListAllTrash(r.Context(), 50)
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not read trash entries")
		return
	}
	if entries == nil {
		entries = []store.TrashEntry{}
	}
	util.WriteJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (p *Server) handleTrashRestore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !decode(w, r, &body) {
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		fail(w, http.StatusBadRequest, "bad_request", "id is required")
		return
	}
	entry, err := p.store.GetTrash(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "not_found", "no such trash entry")
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not read trash entry")
		return
	}
	ws, err := p.store.GetWorkspace(r.Context(), entry.WorkspaceID)
	if err != nil {
		fail(w, http.StatusNotFound, "unknown_workspace", "the workspace for this trash entry is no longer registered")
		return
	}
	guard, err := workspace.New(ws.Path, p.cfg.DataDir)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not open workspace")
		return
	}
	dest, err := resolveRestorePath(guard, entry.OrigPath)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_path", err.Error())
		return
	}
	if _, err := os.Stat(dest); err == nil {
		fail(w, http.StatusConflict, "already_exists", fmt.Sprintf("%s already exists and was not overwritten", entry.OrigPath))
		return
	}
	trashRoot := filepath.Join(p.cfg.DataDir, "trash", entry.WorkspaceID)
	src := filepath.Clean(entry.TrashPath)
	if !strings.EqualFold(src, trashRoot) && !strings.HasPrefix(strings.ToLower(src), strings.ToLower(trashRoot)+string(filepath.Separator)) {
		fail(w, http.StatusBadRequest, "bad_trash_path", "trash entry points outside workspace trash")
		return
	}
	if _, err := os.Stat(src); err != nil {
		fail(w, http.StatusNotFound, "file_missing", "the trashed file is no longer on disk")
		return
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", "could not recreate parent directory")
		return
	}
	if err := moveTrashFile(src, dest); err != nil {
		fail(w, http.StatusInternalServerError, "unavailable", err.Error())
		return
	}
	_ = p.store.DeleteTrash(r.Context(), entry.ID)
	p.events.Publish("trash_restored", map[string]string{
		"id":           entry.ID,
		"workspace_id": entry.WorkspaceID,
		"path":         entry.OrigPath,
	})
	util.WriteJSON(w, http.StatusOK, map[string]any{
		"restored":     entry.OrigPath,
		"workspace_id": entry.WorkspaceID,
		"id":           entry.ID,
	})
}

func resolveRestorePath(g *workspace.Guard, rel string) (string, error) {
	if p, err := g.Resolve(rel); err == nil {
		return p, nil
	} else if !errors.Is(err, workspace.ErrNotFound) && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	clean := filepath.Clean(rel)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("restore path escapes workspace")
	}
	// Walk up until we find an existing ancestor that the guard accepts.
	cur := filepath.Dir(clean)
	for cur != "." && cur != string(filepath.Separator) && cur != "" {
		if _, err := g.Resolve(cur); err == nil {
			break
		} else if !errors.Is(err, workspace.ErrNotFound) && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return filepath.Join(g.Root(), clean), nil
}

func moveTrashFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open trashed file: %w", err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create restored file: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("copy restored file: %w", err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("flush restored file: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("close restored file: %w", err)
	}
	if err := os.Remove(src); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("remove trashed copy: %w", err)
	}
	return nil
}
