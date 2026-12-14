package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/store"
)

type stubJobControl struct {
	stoppedWorkspaces []string
	cmds              int
	maxCmds           int
	failStreak        int
	maxFailStreak     int
}

func (s *stubJobControl) StopJob(id, reason string) error                       { return nil }
func (s *stubJobControl) StopJobsForConnection(connectionID, reason string) int { return 0 }
func (s *stubJobControl) ForgetConnection(connectionID string)                  {}
func (s *stubJobControl) StopJobsForWorkspace(connID, wsID, reason string) int {
	s.stoppedWorkspaces = append(s.stoppedWorkspaces, wsID)
	return 1
}
func (s *stubJobControl) JobLogTail(id string, tailBytes int64) (string, string, int64, int64, error) {
	return "", "", 0, 0, nil
}
func (s *stubJobControl) UnattendedStats() (int, int, int, int) {
	return s.cmds, s.maxCmds, s.failStreak, s.maxFailStreak
}

func newTestPanel(t *testing.T) (*Server, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bridge.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{DataDir: dir}
	srv := New(cfg, st, nil)
	return srv, st, dir
}

func seedConnection(t *testing.T, st *store.Store, connID string) {
	t.Helper()
	err := st.InsertToken(context.Background(), store.Token{
		Kind:         "refresh",
		Key:          "tok-" + connID,
		ClientID:     "test-client",
		ConnectionID: connID,
		Scopes:       "mcp",
		Resource:     "http://127.0.0.1:8765/mcp",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("seed connection: %v", err)
	}
}

func postJSON(h http.HandlerFunc, path string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestHandleAddPrefix(t *testing.T) {
	srv, st, dir := newTestPanel(t)
	ctx := context.Background()
	wsDir := filepath.Join(dir, "ws1")
	_ = os.MkdirAll(wsDir, 0o755)
	if err := st.AddWorkspace(ctx, "ws1", wsDir, true); err != nil {
		t.Fatal(err)
	}
	seedConnection(t, st, "conn1")

	// Without an existing policy row, adding a prefix returns 404.
	rec := postJSON(srv.handleAddPrefix, "/api/prefixes/add", map[string]string{
		"connection_id": "conn1",
		"workspace_id":  "ws1",
		"prefix":        "go test",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 without policy, got %d: %s", rec.Code, rec.Body.String())
	}

	if _, err := st.GrantPermission(ctx, "conn1", "ws1", store.PermRead, store.DecisionAllow); err != nil {
		t.Fatal(err)
	}

	// Safe prefix succeeds.
	rec = postJSON(srv.handleAddPrefix, "/api/prefixes/add", map[string]string{
		"connection_id": "conn1",
		"workspace_id":  "ws1",
		"prefix":        "go test",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	prefixes, err := st.CommandPrefixes(ctx, "conn1", "ws1")
	if err != nil || len(prefixes) != 1 || prefixes[0] != "go test" {
		t.Fatalf("unexpected prefixes: %v err=%v", prefixes, err)
	}

	// High-risk prefix rejected.
	rec = postJSON(srv.handleAddPrefix, "/api/prefixes/add", map[string]string{
		"connection_id": "conn1",
		"workspace_id":  "ws1",
		"prefix":        "rm -rf",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for high-risk prefix, got %d: %s", rec.Code, rec.Body.String())
	}

	// Compound command rejected.
	rec = postJSON(srv.handleAddPrefix, "/api/prefixes/add", map[string]string{
		"connection_id": "conn1",
		"workspace_id":  "ws1",
		"prefix":        "go test && echo hi",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for compound prefix, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleRemoveWorkspace(t *testing.T) {
	srv, st, dir := newTestPanel(t)
	jc := &stubJobControl{}
	srv.SetJobControl(jc)
	ctx := context.Background()

	ws1 := filepath.Join(dir, "ws1")
	ws2 := filepath.Join(dir, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	_ = st.AddWorkspace(ctx, "ws1", ws1, true)
	_ = st.AddWorkspace(ctx, "ws2", ws2, false)
	seedConnection(t, st, "conn1")

	rec := postJSON(srv.handleRemoveWorkspace, "/api/workspaces/remove", map[string]string{"id": "ws1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	remaining, err := st.ListWorkspaces(ctx)
	if err != nil || len(remaining) != 1 || remaining[0].ID != "ws2" || !remaining[0].IsDefault {
		t.Fatalf("expected ws2 promoted to default, got %+v err=%v", remaining, err)
	}
	if len(jc.stoppedWorkspaces) != 1 || jc.stoppedWorkspaces[0] != "ws1" {
		t.Fatalf("expected workspace jobs stopped, got %v", jc.stoppedWorkspaces)
	}

	// Removing unknown workspace returns 404.
	rec = postJSON(srv.handleRemoveWorkspace, "/api/workspaces/remove", map[string]string{"id": "missing"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestHandleTrashListAndRestore(t *testing.T) {
	srv, st, dir := newTestPanel(t)
	ctx := context.Background()

	wsDir := t.TempDir()
	_ = st.AddWorkspace(ctx, "ws1", wsDir, true)

	trashDir := filepath.Join(dir, "trash", "ws1")
	_ = os.MkdirAll(trashDir, 0o755)
	trashFile := filepath.Join(trashDir, "t1_hello.txt")
	if err := os.WriteFile(trashFile, []byte("restored content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertTrash(ctx, store.TrashEntry{
		ID:          "t1",
		WorkspaceID: "ws1",
		OrigPath:    "sub/hello.txt",
		TrashPath:   trashFile,
		DeletedAt:   time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	// List all trash entries.
	req := httptest.NewRequest(http.MethodGet, "/api/trash", nil)
	rec := httptest.NewRecorder()
	srv.handleTrashList(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Entries []store.TrashEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Entries) != 1 || listResp.Entries[0].ID != "t1" {
		t.Fatalf("unexpected trash entries: %+v", listResp.Entries)
	}

	// Restore succeeds and creates parent dir.
	rec = postJSON(srv.handleTrashRestore, "/api/trash/restore", map[string]string{"id": "t1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on restore, got %d: %s", rec.Code, rec.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(wsDir, "sub", "hello.txt"))
	if err != nil || string(got) != "restored content" {
		t.Fatalf("unexpected restored file: %q err=%v", string(got), err)
	}

	// Refuses to overwrite existing file (409).
	trashFile2 := filepath.Join(trashDir, "t2_hello.txt")
	_ = os.WriteFile(trashFile2, []byte("other"), 0o644)
	_ = st.InsertTrash(ctx, store.TrashEntry{
		ID:          "t2",
		WorkspaceID: "ws1",
		OrigPath:    "sub/hello.txt",
		TrashPath:   trashFile2,
		DeletedAt:   time.Now().Unix(),
	})
	rec = postJSON(srv.handleTrashRestore, "/api/trash/restore", map[string]string{"id": "t2"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict on existing file, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleBatchDecideApproval(t *testing.T) {
	srv, st, _ := newTestPanel(t)
	ctx := context.Background()

	now := time.Now().Unix()
	exp := time.Now().Add(5 * time.Minute).Unix()
	_ = st.InsertApproval(ctx, store.Approval{
		ID:            "apr1",
		ConnectionID:  "c1",
		WorkspaceID:   "ws1",
		Action:        "run_command",
		PermissionKey: store.PermCommand,
		Risk:          "ask",
		Targets:       []string{},
		Payload:       "{}",
		AllowOptions:  []string{store.ApprovalAllowOnce, store.ApprovalDeny},
		CreatedAt:     now,
		ExpiresAt:     exp,
	})
	_ = st.InsertApproval(ctx, store.Approval{
		ID:            "apr2",
		ConnectionID:  "c1",
		WorkspaceID:   "ws1",
		Action:        "run_command",
		PermissionKey: store.PermCommand,
		Risk:          "ask",
		Targets:       []string{},
		Payload:       "{}",
		AllowOptions:  []string{store.ApprovalAllowOnce, store.ApprovalDeny},
		CreatedAt:     now,
		ExpiresAt:     exp,
	})

	// Disallowed batch decision rejected.
	rec := postJSON(srv.handleApprovalDecideBatch, "/api/approvals/decide-batch", map[string]any{
		"ids":      []string{"apr1"},
		"decision": "allow_all",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for allow_all batch, got %d", rec.Code)
	}

	// Valid batch decision succeeds.
	rec = postJSON(srv.handleApprovalDecideBatch, "/api/approvals/decide-batch", map[string]any{
		"ids":      []string{"apr1", "apr2", "missing"},
		"decision": "deny",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK     int `json:"ok"`
		Failed int `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.OK != 2 || resp.Failed != 1 {
		t.Fatalf("expected ok=2 failed=1, got %+v", resp)
	}
}

func TestStatusIncludesUnattendedTelemetry(t *testing.T) {
	srv, _, _ := newTestPanel(t)
	srv.SetJobControl(&stubJobControl{
		cmds:          14,
		maxCmds:       120,
		failStreak:    2,
		maxFailStreak: 6,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	rec := httptest.NewRecorder()
	srv.handleStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	stats, ok := body["unattended_stats"].(map[string]any)
	if !ok {
		t.Fatalf("missing unattended_stats in status: %v", body)
	}
	if stats["commands"] != float64(14) || stats["max_commands"] != float64(120) ||
		stats["fail_streak"] != float64(2) || stats["max_failures"] != float64(6) {
		t.Fatalf("unexpected unattended_stats: %+v", stats)
	}
}
