// Package store owns the SQLite database: migrations, OAuth records, the
// pairing window and per-(connection, workspace) policies.
//
// Every secret that reaches the database is a SHA-256 hash; plaintext tokens
// and codes exist only in the HTTP response that created them.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/util"
	_ "modernc.org/sqlite" // pure-Go driver, no CGO
)

// ErrNotFound is returned when a lookup finds no row.
var ErrNotFound = errors.New("not found")

// Store is a handle on the state database.
type Store struct {
	db              *sql.DB
	approvalMu      sync.Mutex
	approvalWaiters map[string][]chan struct{}
}

// Open creates the state directory if needed, opens the database and applies
// migrations.
func Open(ctx context.Context, dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	// 0o700 means nothing on Windows, and a permissive umask can widen it on
	// POSIX. The directory holds token hashes, policies and the panel secrets.
	if err := util.RestrictToCurrentUser(dataDir); err != nil {
		return nil, fmt.Errorf("secure data dir: %w", err)
	}
	path := filepath.Join(dataDir, "data.sqlite")
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// One writer only: the modernc driver serialises writes anyway, and this
	// keeps "read a row, then decide" sequences free of SQLITE_BUSY surprises.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	// SQLite creates the file (and its -wal/-shm siblings) when the connection
	// opens, so they only exist now. Tighten them after the schema is in
	// place; the directory ACL above stops new files inheriting anything
	// permissive, and this covers databases created before that was true.
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(f); err != nil {
			continue
		}
		if err := util.RestrictToCurrentUser(f); err != nil {
			db.Close()
			return nil, fmt.Errorf("secure %s: %w", filepath.Base(f), err)
		}
	}
	return s, nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the handle for packages that need ad-hoc queries.
func (s *Store) DB() *sql.DB { return s.db }

const schema = `
CREATE TABLE IF NOT EXISTS _meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);

CREATE TABLE IF NOT EXISTS settings (
    id   INTEGER PRIMARY KEY CHECK (id = 1),
    data TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS workspaces (
    id         TEXT PRIMARY KEY,
    path       TEXT NOT NULL UNIQUE,
    is_default INTEGER NOT NULL DEFAULT 0,
    tasks_json TEXT NOT NULL DEFAULT '{}',
    created_at INTEGER NOT NULL
);

-- One row per (connection, workspace). No row means every permission is deny.
CREATE TABLE IF NOT EXISTS policies (
    connection_id TEXT NOT NULL,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    revision      INTEGER NOT NULL DEFAULT 1,
    read          TEXT NOT NULL DEFAULT 'deny',
    write         TEXT NOT NULL DEFAULT 'deny',
    "delete"      TEXT NOT NULL DEFAULT 'deny',
    push          TEXT NOT NULL DEFAULT 'deny',
    command       TEXT NOT NULL DEFAULT 'deny',
    command_allow_prefixes TEXT NOT NULL DEFAULT '[]',
    granted_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    PRIMARY KEY (connection_id, workspace_id)
);

-- Pairing window: closed by default (pairing_open_until = 0).
CREATE TABLE IF NOT EXISTS pairing_state (
    id                 INTEGER PRIMARY KEY CHECK (id = 1),
    pairing_open_until INTEGER NOT NULL DEFAULT 0,
    opened_at          INTEGER,
    opened_by_ip       TEXT
);
INSERT OR IGNORE INTO pairing_state (id, pairing_open_until) VALUES (1, 0);

CREATE TABLE IF NOT EXISTS pairing_requests (
    id           TEXT PRIMARY KEY,
    pending_key  TEXT NOT NULL,
    client_id    TEXT NOT NULL,
    client_name  TEXT,
    redirect_uri TEXT NOT NULL,
    client_ip    TEXT,
    user_agent   TEXT,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pairing_expires ON pairing_requests(expires_at);

CREATE TABLE IF NOT EXISTS oauth_clients (
    client_id          TEXT PRIMARY KEY,
    client_secret_hash TEXT,
    redirect_uris      TEXT NOT NULL,
    metadata_json      TEXT NOT NULL,
    created_at         INTEGER NOT NULL,
    expires_at         INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_pending (
    key         TEXT PRIMARY KEY,
    client_id   TEXT NOT NULL,
    params_json TEXT NOT NULL,
    approved    INTEGER NOT NULL DEFAULT 0,
    expires_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pending_expires ON oauth_pending(expires_at);

CREATE TABLE IF NOT EXISTS oauth_codes (
    key         TEXT PRIMARY KEY,
    client_id   TEXT NOT NULL,
    params_json TEXT NOT NULL,
    expires_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS oauth_tokens (
    kind          TEXT NOT NULL,
    key           TEXT NOT NULL,
    client_id     TEXT NOT NULL,
    connection_id TEXT NOT NULL,
    scopes        TEXT NOT NULL,
    resource      TEXT NOT NULL,
    expires_at    INTEGER NOT NULL,
    PRIMARY KEY (kind, key)
);
CREATE INDEX IF NOT EXISTS idx_tokens_conn ON oauth_tokens(connection_id);
CREATE INDEX IF NOT EXISTS idx_tokens_client ON oauth_tokens(client_id);

CREATE TABLE IF NOT EXISTS approvals (
    id                 TEXT PRIMARY KEY,
    connection_id      TEXT NOT NULL,
    workspace_id       TEXT NOT NULL,
    session_key        TEXT,
    action             TEXT NOT NULL,
    permission_key     TEXT NOT NULL,
    risk               TEXT NOT NULL DEFAULT 'normal',
    targets_json       TEXT NOT NULL,
    payload_json       TEXT NOT NULL,
    diff               TEXT,
    impact             TEXT,
    command            TEXT,
    cwd                TEXT,
    allow_options_json TEXT NOT NULL DEFAULT '[]',
    policy_revision    INTEGER NOT NULL,
    status             TEXT NOT NULL DEFAULT 'pending',
    decision           TEXT,
    result_json        TEXT,
    created_at         INTEGER NOT NULL,
    expires_at         INTEGER NOT NULL,
    decided_at         INTEGER
);
CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status, expires_at);

CREATE TABLE IF NOT EXISTS jobs (
    id            TEXT PRIMARY KEY,
    connection_id TEXT NOT NULL,
    workspace_id  TEXT NOT NULL,
    command       TEXT NOT NULL,
    argv_json     TEXT,
    cwd           TEXT NOT NULL,
    status        TEXT NOT NULL,
    risk          TEXT,
    exit_code     INTEGER,
    log_path      TEXT NOT NULL,
    started_at    INTEGER NOT NULL,
    ended_at      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_jobs_started ON jobs(started_at DESC);

CREATE TABLE IF NOT EXISTS audit (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    at             INTEGER NOT NULL,
    connection_id  TEXT,
    workspace_id   TEXT,
    tool           TEXT NOT NULL,
    permission_key TEXT,
    risk           TEXT,
    args_summary   TEXT NOT NULL,
    outcome        TEXT NOT NULL,
    approval_id    TEXT,
    duration_ms    INTEGER,
    exit_code      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_audit_at ON audit(at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_ws_at ON audit(workspace_id, at DESC);

CREATE TABLE IF NOT EXISTS trash (
    id           TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL,
    orig_path    TEXT NOT NULL,
    trash_path   TEXT NOT NULL,
    deleted_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_trash_ws_del ON trash(workspace_id, deleted_at DESC);
CREATE INDEX IF NOT EXISTS idx_trash_del ON trash(deleted_at DESC);

CREATE TABLE IF NOT EXISTS env_vars (
    scope      TEXT NOT NULL DEFAULT '',
    key        TEXT NOT NULL,
    value      TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (scope, key)
);
`

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	// A column added after a table shipped has to be added to databases that
	// already have the table: CREATE TABLE IF NOT EXISTS leaves an existing
	// one alone, so a build reading a new column would fail against every
	// database created before it.
	if err := s.addMissingColumns(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO _meta (key, value) VALUES ('schema_version', '2')
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`)
	if err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}
	return nil
}

// addedColumns are the columns introduced after a table first shipped.
var addedColumns = []struct {
	table  string
	column string
	decl   string
}{
	// jobs.risk arrived with M4's command execution: the panel shows a
	// command's risk level beside it, and the audit trail carries it.
	{"jobs", "risk", "TEXT"},
}

// addMissingColumns adds any column that a database created by an older build
// does not have. It reads the table's own column list rather than inferring
// from the schema version, so an upgrade works whichever build made the file.
func (s *Store) addMissingColumns(ctx context.Context) error {
	for _, c := range addedColumns {
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", c.table))
		if err != nil {
			return fmt.Errorf("read %s columns: %w", c.table, err)
		}
		found := false
		for rows.Next() {
			var cid int
			var name, typ string
			var notNull, pk int
			var dflt any
			if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
				rows.Close()
				return fmt.Errorf("read %s columns: %w", c.table, err)
			}
			if name == c.column {
				found = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("read %s columns: %w", c.table, err)
		}
		rows.Close()
		if found {
			continue
		}
		// The table and column names come from the fixed list above, never
		// from a caller, so this interpolation cannot carry SQL.
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", c.table, c.column, c.decl)
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("add %s.%s: %w", c.table, c.column, err)
		}
	}
	return nil
}

func now() int64 { return time.Now().Unix() }

// ---------------------------------------------------------------- workspaces

// Workspace is a registered project directory.
type Workspace struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	IsDefault bool   `json:"is_default"`
	CreatedAt int64  `json:"created_at"`
}

// ListWorkspaces returns every registered workspace, default first.
func (s *Store) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, path, is_default, created_at FROM workspaces ORDER BY is_default DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		var w Workspace
		if err := rows.Scan(&w.ID, &w.Path, &w.IsDefault, &w.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetWorkspace looks up a single workspace by id.
func (s *Store) GetWorkspace(ctx context.Context, id string) (*Workspace, error) {
	var w Workspace
	err := s.db.QueryRowContext(ctx,
		`SELECT id, path, is_default, created_at FROM workspaces WHERE id = ?`, id).
		Scan(&w.ID, &w.Path, &w.IsDefault, &w.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// AddWorkspace registers a workspace. Registering a workspace grants nothing:
// permissions live in policies and are per (connection, workspace).
func (s *Store) AddWorkspace(ctx context.Context, id, path string, isDefault bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if isDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE workspaces SET is_default = 0`); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO workspaces (id, path, is_default, created_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET path = excluded.path, is_default = excluded.is_default`,
		id, path, isDefault, now())
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveWorkspace unregisters a workspace by id. Foreign-key cascades remove
// its per-connection policy rows. If the removed workspace was the default, the
// first remaining workspace (alphabetically) becomes default.
func (s *Store) RemoveWorkspace(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var wasDefault bool
	err = tx.QueryRowContext(ctx, `SELECT is_default FROM workspaces WHERE id = ?`, id).Scan(&wasDefault)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM workspaces WHERE id = ?`, id); err != nil {
		return err
	}
	if wasDefault {
		_, _ = tx.ExecContext(ctx, `UPDATE workspaces SET is_default = 1 WHERE id = (SELECT id FROM workspaces ORDER BY id LIMIT 1)`)
	}
	return tx.Commit()
}

// ------------------------------------------------------------------ policies

// Permission keys.
const (
	PermRead    = "read"
	PermWrite   = "write"
	PermDelete  = "delete"
	PermPush    = "push"
	PermCommand = "command"
)

// Decisions.
const (
	DecisionAllow = "allow"
	DecisionAsk   = "ask"
	DecisionDeny  = "deny"
)

// Policy is one (connection, workspace) grant. The tags matter: the panel
// reads these fields as snake_case, and without them the grant UI would show
// every workspace as "not granted" no matter what the database says.
type Policy struct {
	ConnectionID string `json:"connection_id"`
	WorkspaceID  string `json:"workspace_id"`
	Revision     int64  `json:"revision"`
	Read         string `json:"read"`
	Write        string `json:"write"`
	Delete       string `json:"delete"`
	Push         string `json:"push"`
	Command      string `json:"command"`
	GrantedAt    int64  `json:"granted_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

// Perm returns the decision stored for a permission key.
func (p *Policy) Perm(key string) string {
	switch key {
	case PermRead:
		return p.Read
	case PermWrite:
		return p.Write
	case PermDelete:
		return p.Delete
	case PermPush:
		return p.Push
	case PermCommand:
		return p.Command
	}
	return DecisionDeny
}

func validPermKey(key string) bool {
	switch key {
	case PermRead, PermWrite, PermDelete, PermPush, PermCommand:
		return true
	}
	return false
}

// GetPolicy returns the grant for (connection, workspace). A missing row is
// reported as ErrNotFound and must be treated as deny-all: approving a pairing
// never writes a row here.
func (s *Store) GetPolicy(ctx context.Context, connectionID, workspaceID string) (*Policy, error) {
	var p Policy
	err := s.db.QueryRowContext(ctx, `
		SELECT connection_id, workspace_id, revision, read, write, "delete", push, command, granted_at, updated_at
		FROM policies WHERE connection_id = ? AND workspace_id = ?`, connectionID, workspaceID).
		Scan(&p.ConnectionID, &p.WorkspaceID, &p.Revision, &p.Read, &p.Write, &p.Delete,
			&p.Push, &p.Command, &p.GrantedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListPolicies returns every grant for one connection.
func (s *Store) ListPolicies(ctx context.Context, connectionID string) ([]Policy, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT connection_id, workspace_id, revision, read, write, "delete", push, command, granted_at, updated_at
		FROM policies WHERE connection_id = ? ORDER BY workspace_id`, connectionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Policy
	for rows.Next() {
		var p Policy
		if err := rows.Scan(&p.ConnectionID, &p.WorkspaceID, &p.Revision, &p.Read, &p.Write,
			&p.Delete, &p.Push, &p.Command, &p.GrantedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListAllPolicies returns every grant grouped by connection_id in a single query.
func (s *Store) ListAllPolicies(ctx context.Context) (map[string][]Policy, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT connection_id, workspace_id, revision, read, write, "delete", push, command, granted_at, updated_at
		FROM policies ORDER BY connection_id, workspace_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string][]Policy)
	for rows.Next() {
		var p Policy
		if err := rows.Scan(&p.ConnectionID, &p.WorkspaceID, &p.Revision, &p.Read, &p.Write,
			&p.Delete, &p.Push, &p.Command, &p.GrantedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out[p.ConnectionID] = append(out[p.ConnectionID], p)
	}
	return out, rows.Err()
}

// GrantPermission explicitly grants one permission key for (connection,
// workspace), creating the policy row on first grant. It never touches any
// other key, so granting `read` leaves write/delete/push/command at deny.
func (s *Store) GrantPermission(ctx context.Context, connectionID, workspaceID, permKey, decision string) (int64, error) {
	if !validPermKey(permKey) {
		return 0, fmt.Errorf("unknown permission key %q", permKey)
	}
	if decision != DecisionAllow && decision != DecisionAsk && decision != DecisionDeny {
		return 0, fmt.Errorf("invalid decision %q", decision)
	}
	// permKey is validated against a fixed set above, so this interpolation
	// cannot carry caller-controlled SQL.
	stmt := fmt.Sprintf(`
		INSERT INTO policies (connection_id, workspace_id, "%[1]s", granted_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(connection_id, workspace_id) DO UPDATE SET
			"%[1]s" = excluded."%[1]s",
			revision = policies.revision + 1,
			updated_at = excluded.updated_at`, permKey)
	if _, err := s.db.ExecContext(ctx, stmt, connectionID, workspaceID, decision, now(), now()); err != nil {
		return 0, err
	}
	p, err := s.GetPolicy(ctx, connectionID, workspaceID)
	if err != nil {
		return 0, err
	}
	return p.Revision, nil
}

// RevokePolicy removes the whole grant for (connection, workspace).
func (s *Store) RevokePolicy(ctx context.Context, connectionID, workspaceID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM policies WHERE connection_id = ? AND workspace_id = ?`, connectionID, workspaceID)
	return err
}

// ----------------------------------------------------------- pairing window

// PairingState describes the pairing window.
type PairingState struct {
	OpenUntil int64  `json:"open_until"`
	OpenedAt  int64  `json:"opened_at"`
	OpenedBy  string `json:"opened_by"`
}

// PairingOpen reports whether the window currently accepts new pairings.
func (ps PairingState) PairingOpen() bool { return ps.OpenUntil > now() }

// PairingState reads the single pairing_state row.
func (s *Store) PairingState(ctx context.Context) (PairingState, error) {
	var ps PairingState
	var openedAt sql.NullInt64
	var openedBy sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT pairing_open_until, opened_at, opened_by_ip FROM pairing_state WHERE id = 1`).
		Scan(&ps.OpenUntil, &openedAt, &openedBy)
	if err != nil {
		return ps, err
	}
	if openedAt.Valid {
		ps.OpenedAt = openedAt.Int64
	}
	if openedBy.Valid {
		ps.OpenedBy = openedBy.String
	}
	return ps, nil
}

// OpenPairingWindow opens the window for the given duration.
func (s *Store) OpenPairingWindow(ctx context.Context, d time.Duration, byIP string) (PairingState, error) {
	until := time.Now().Add(d).Unix()
	_, err := s.db.ExecContext(ctx,
		`UPDATE pairing_state SET pairing_open_until = ?, opened_at = ?, opened_by_ip = ? WHERE id = 1`,
		until, now(), byIP)
	if err != nil {
		return PairingState{}, err
	}
	return s.PairingState(ctx)
}

// ClosePairingWindow closes the window immediately and voids every pairing
// request that has not been approved yet.
//
// Without the cleanup, requests created while the window was open would keep
// occupying the pending quota (16) until their own TTL ran out, so an attacker
// who filled the quota during one window could keep the owner from pairing
// even after closing and reopening it.
func (s *Store) ClosePairingWindow(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM oauth_pending WHERE approved = 0`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM pairing_requests WHERE pending_key NOT IN (SELECT key FROM oauth_pending)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE pairing_state SET pairing_open_until = 0 WHERE id = 1`); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------- pairing requests

// PairingRequest is a pending pairing, shown in the panel so the owner can
// check who is asking before approving.
type PairingRequest struct {
	ID          string `json:"id"`
	PendingKey  string `json:"-"`
	ClientID    string `json:"client_id"`
	ClientName  string `json:"client_name"`
	RedirectURI string `json:"redirect_uri"`
	ClientIP    string `json:"client_ip"`
	UserAgent   string `json:"user_agent"`
	CreatedAt   int64  `json:"created_at"`
	ExpiresAt   int64  `json:"expires_at"`
}

// CountPendingPairings counts live pairing requests (used for the quota).
func (s *Store) CountPendingPairings(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pairing_requests WHERE expires_at > ?`, now()).Scan(&n)
	return n, err
}

// InsertPairing stores a pairing request and its pending record in one
// transaction. pendingKey is SHA256(pairing code).
func (s *Store) InsertPairing(ctx context.Context, req PairingRequest, paramsJSON string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO oauth_pending (key, client_id, params_json, approved, expires_at)
		VALUES (?, ?, ?, 0, ?)`,
		req.PendingKey, req.ClientID, paramsJSON, req.ExpiresAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pairing_requests (id, pending_key, client_id, client_name, redirect_uri, client_ip, user_agent, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.ID, req.PendingKey, req.ClientID, req.ClientName, req.RedirectURI,
		req.ClientIP, req.UserAgent, req.CreatedAt, req.ExpiresAt); err != nil {
		return err
	}
	return tx.Commit()
}

// ListPairings returns live pairing requests, newest first.
func (s *Store) ListPairings(ctx context.Context) ([]PairingRequest, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, pending_key, client_id, COALESCE(client_name, ''), redirect_uri,
		       COALESCE(client_ip, ''), COALESCE(user_agent, ''), created_at, expires_at
		FROM pairing_requests WHERE expires_at > ? ORDER BY created_at DESC`, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PairingRequest
	for rows.Next() {
		var r PairingRequest
		if err := rows.Scan(&r.ID, &r.PendingKey, &r.ClientID, &r.ClientName, &r.RedirectURI,
			&r.ClientIP, &r.UserAgent, &r.CreatedAt, &r.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PendingState is the state of a pairing code as seen by the waiting page.
type PendingState struct {
	Exists   bool
	Approved bool
	Params   string
	ClientID string
}

// LookupPending finds a pending record by SHA256(pairing code).
func (s *Store) LookupPending(ctx context.Context, key string) (PendingState, error) {
	var st PendingState
	err := s.db.QueryRowContext(ctx,
		`SELECT params_json, approved, client_id FROM oauth_pending WHERE key = ? AND expires_at > ?`,
		key, now()).Scan(&st.Params, &st.Approved, &st.ClientID)
	if errors.Is(err, sql.ErrNoRows) {
		return PendingState{}, nil
	}
	if err != nil {
		return PendingState{}, err
	}
	st.Exists = true
	return st, nil
}

// ConsumeApprovedPending atomically claims an approved pairing and stores the
// authorization code it is entitled to, all in one transaction.
//
// It exists so that two concurrent polls of the same pairing code can never
// both mint a code: the DELETE ... RETURNING is a single statement, so only
// one of them sees a row. The second gets ErrNotFound.
func (s *Store) ConsumeApprovedPending(ctx context.Context, pendingKey, codeKey string, codeTTL time.Duration) (clientID, paramsJSON string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	until := time.Now().Add(codeTTL).Unix()
	err = tx.QueryRowContext(ctx, `
		DELETE FROM oauth_pending
		WHERE key = ? AND approved = 1 AND expires_at > ?
		RETURNING client_id, params_json`, pendingKey, now()).
		Scan(&clientID, &paramsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_codes (key, client_id, params_json, expires_at) VALUES (?, ?, ?, ?)`,
		codeKey, clientID, paramsJSON, until); err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM pairing_requests WHERE pending_key = ?`, pendingKey); err != nil {
		return "", "", err
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	return clientID, paramsJSON, nil
}

// ApprovePairing marks a pairing approved and shortens its TTL. pendingKey is
// SHA256(pairing code), so approval is bound to the code the owner read off
// the waiting page rather than to a row id. It writes no policies row:
// approval grants a connection identity and nothing else.
//
// Approving twice returns ErrNotFound: the `approved = 0` condition keeps a
// second click (or a replayed panel request) from restarting the window in
// which the code can be claimed.
func (s *Store) ApprovePairing(ctx context.Context, pendingKey string, ttl time.Duration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	until := time.Now().Add(ttl).Unix()
	res, err := tx.ExecContext(ctx,
		`UPDATE oauth_pending SET approved = 1, expires_at = ?
		 WHERE key = ? AND approved = 0 AND expires_at > ?`,
		until, pendingKey, now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE pairing_requests SET expires_at = ? WHERE pending_key = ?`, until, pendingKey); err != nil {
		return err
	}
	return tx.Commit()
}

// RejectPairing deletes a pending pairing and its request row.
func (s *Store) RejectPairing(ctx context.Context, pendingKey string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_pending WHERE key = ?`, pendingKey); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pairing_requests WHERE pending_key = ?`, pendingKey); err != nil {
		return err
	}
	return tx.Commit()
}

// PendingKeyForRequest returns the pending key behind a pairing request id.
// It reports ErrNotFound for a request that expired or was already handled.
func (s *Store) PendingKeyForRequest(ctx context.Context, requestID string) (string, error) {
	var key string
	err := s.db.QueryRowContext(ctx,
		`SELECT pending_key FROM pairing_requests WHERE id = ? AND expires_at > ?`,
		requestID, now()).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return key, nil
}

// ------------------------------------------------------------------- codes

// ConsumeCode atomically deletes and returns an authorization code record.
// Returning the row only if the DELETE affected it makes replay impossible.
func (s *Store) ConsumeCode(ctx context.Context, key string) (clientID, paramsJSON string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx,
		`SELECT client_id, params_json FROM oauth_codes WHERE key = ? AND expires_at > ?`,
		key, now()).Scan(&clientID, &paramsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM oauth_codes WHERE key = ?`, key)
	if err != nil {
		return "", "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", "", ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	return clientID, paramsJSON, nil
}

// ------------------------------------------------------------------ tokens

// Token kinds.
const (
	KindAccess  = "access"
	KindRefresh = "refresh"
)

// Token is a stored token record. Key is the hash, never the plaintext.
type Token struct {
	Kind         string
	Key          string
	ClientID     string
	ConnectionID string
	Scopes       string
	Resource     string
	ExpiresAt    int64
}

// Token lifetimes. They live here because ListConnections derives link age
// from them; the OAuth package sets the same values when issuing tokens.
const (
	AccessTokenTTL  = 30 * time.Minute
	RefreshTokenTTL = 90 * 24 * time.Hour
)

// InsertToken stores a hashed token.
func (s *Store) InsertToken(ctx context.Context, t Token) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO oauth_tokens (kind, key, client_id, connection_id, scopes, resource, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.Kind, t.Key, t.ClientID, t.ConnectionID, t.Scopes, t.Resource, t.ExpiresAt)
	return err
}

// LookupToken finds a token by kind and hash.
func (s *Store) LookupToken(ctx context.Context, kind, key string) (*Token, error) {
	var t Token
	err := s.db.QueryRowContext(ctx, `
		SELECT kind, key, client_id, connection_id, scopes, resource, expires_at
		FROM oauth_tokens WHERE kind = ? AND key = ?`, kind, key).
		Scan(&t.Kind, &t.Key, &t.ClientID, &t.ConnectionID, &t.Scopes, &t.Resource, &t.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ExtendToken pushes out the expiry of an existing token. Refresh tokens are
// never rotated: the same hash stays valid and only its expiry moves.
func (s *Store) ExtendToken(ctx context.Context, kind, key string, expiresAt int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE oauth_tokens SET expires_at = ? WHERE kind = ? AND key = ?`, expiresAt, kind, key)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Connection is a linked client as shown in the panel.
type Connection struct {
	ID         string   `json:"id"`
	ClientID   string   `json:"client_id"`
	Scopes     string   `json:"scopes"`
	ExpiresAt  int64    `json:"expires_at"`
	FirstSeen  int64    `json:"first_seen"`
	LastSeen   int64    `json:"last_seen"`
	Workspaces []string `json:"workspaces"`
}

// ListConnections returns one row per connection id with a live refresh
// token. It reports when the link was established (refresh expiry minus its
// lifetime) and when it was last refreshed.
func (s *Store) ListConnections(ctx context.Context) ([]Connection, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT connection_id, MAX(client_id), MAX(scopes), MAX(expires_at), MIN(expires_at)
		FROM oauth_tokens WHERE kind = 'refresh' AND expires_at > ?
		GROUP BY connection_id ORDER BY connection_id`, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		var c Connection
		if err := rows.Scan(&c.ID, &c.ClientID, &c.Scopes, &c.ExpiresAt, &c.FirstSeen); err != nil {
			return nil, err
		}
		c.LastSeen = c.ExpiresAt - int64(RefreshTokenTTL.Seconds())
		c.FirstSeen = c.FirstSeen - int64(RefreshTokenTTL.Seconds())
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		pRows, err := s.db.QueryContext(ctx,
			`SELECT connection_id, workspace_id FROM policies ORDER BY connection_id, workspace_id`)
		if err != nil {
			return nil, err
		}
		defer pRows.Close()
		byConn := make(map[string][]string, len(out))
		for pRows.Next() {
			var cid, wid string
			if err := pRows.Scan(&cid, &wid); err != nil {
				return nil, err
			}
			byConn[cid] = append(byConn[cid], wid)
		}
		if err := pRows.Err(); err != nil {
			return nil, err
		}
		for i := range out {
			out[i].Workspaces = byConn[out[i].ID]
		}
	}
	return out, nil
}

// CountConnections returns the number of live connections.
func (s *Store) CountConnections(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT connection_id) FROM oauth_tokens WHERE kind = 'refresh' AND expires_at > ?`,
		now()).Scan(&n)
	return n, err
}

// RevokeConnection deletes every token and grant belonging to a connection.
func (s *Store) RevokeConnection(ctx context.Context, connectionID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE connection_id = ?`, connectionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM policies WHERE connection_id = ?`, connectionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE approvals SET status = 'stale' WHERE connection_id = ? AND status = 'pending'`,
		connectionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notifyAllApprovals()
	return nil
}

// RevokeClient removes everything tied to a client id (RFC 7009 style),
// including the grants its connections held. Leaving policies behind would
// mean a later connection that happened to reuse a connection id inherited
// them, so every connection id belonging to the client is fully revoked.
func (s *Store) RevokeClient(ctx context.Context, clientID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT connection_id FROM oauth_tokens WHERE client_id = ?`, clientID)
	if err != nil {
		return err
	}
	var conns []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		conns = append(conns, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, id := range conns {
		if _, err := tx.ExecContext(ctx, `DELETE FROM policies WHERE connection_id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE approvals SET status = 'stale' WHERE connection_id = ? AND status = 'pending'`,
			id); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`DELETE FROM oauth_tokens WHERE client_id = ?`,
		`DELETE FROM oauth_codes WHERE client_id = ?`,
		`DELETE FROM oauth_pending WHERE client_id = ?`,
		`DELETE FROM pairing_requests WHERE client_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, clientID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notifyAllApprovals()
	return nil
}

// ----------------------------------------------------------------- clients

// Client is a dynamically registered OAuth client.
type Client struct {
	ID             string
	SecretHash     string
	RedirectURIs   string // JSON array
	MetadataJSON   string
	CreatedAt      int64
	ExpiresAt      int64
	RegisteredName string
}

// InsertClient stores a DCR registration.
func (s *Store) InsertClient(ctx context.Context, c Client) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO oauth_clients (client_id, client_secret_hash, redirect_uris, metadata_json, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		c.ID, nullIfEmpty(c.SecretHash), c.RedirectURIs, c.MetadataJSON, c.CreatedAt, c.ExpiresAt)
	return err
}

// GetClient looks up a registered client.
func (s *Store) GetClient(ctx context.Context, id string) (*Client, error) {
	var c Client
	var secret sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT client_id, client_secret_hash, redirect_uris, metadata_json, created_at, expires_at
		FROM oauth_clients WHERE client_id = ? AND expires_at > ?`, id, now()).
		Scan(&c.ID, &secret, &c.RedirectURIs, &c.MetadataJSON, &c.CreatedAt, &c.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.SecretHash = secret.String
	c.RegisteredName = clientNameFromMetadata(c.MetadataJSON)
	return &c, nil
}

// CountClients returns the number of live registrations.
func (s *Store) CountClients(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM oauth_clients WHERE expires_at > ?`, now()).Scan(&n)
	return n, err
}

// ------------------------------------------------------------------- audit

// AuditEntry is one tool-call record. It deliberately carries no file
// contents, command output or prompt text (docs/DATA.md §4).
type AuditEntry struct {
	At            int64  `json:"at"`
	ConnectionID  string `json:"connection_id"`
	WorkspaceID   string `json:"workspace_id"`
	Tool          string `json:"tool"`
	PermissionKey string `json:"permission_key"`
	Risk          string `json:"risk"`
	ArgsSummary   string `json:"args_summary"`
	Outcome       string `json:"outcome"`
	ApprovalID    string `json:"approval_id"`
	DurationMS    int64  `json:"duration_ms"`
	ExitCode      *int   `json:"exit_code"`
}

// Audit appends one audit record.
func (s *Store) Audit(ctx context.Context, e AuditEntry) error {
	if e.At == 0 {
		e.At = now()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audit (at, connection_id, workspace_id, tool, permission_key, risk, args_summary, outcome, approval_id, duration_ms, exit_code)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.At, nullIfEmpty(e.ConnectionID), nullIfEmpty(e.WorkspaceID), e.Tool,
		nullIfEmpty(e.PermissionKey), nullIfEmpty(e.Risk), e.ArgsSummary, e.Outcome,
		nullIfEmpty(e.ApprovalID), e.DurationMS, e.ExitCode)
	return err
}

// AuditFilter narrows the audit log. Every field is optional; an empty one
// matches everything, so the panel can show the whole log or one slice of it.
type AuditFilter struct {
	ConnectionID  string
	WorkspaceID   string
	Tool          string
	PermissionKey string
	Outcome       string
	// Since is a unix timestamp; zero means no lower bound.
	Since int64
	Limit int
}

// MaxAuditLimit is the most records one query may return. The panel shows 200
// at a time and an export asks for 5000, so this is a backstop for a caller
// that asks for more than any current caller does — deliberately above the
// export's own limit, so each layer's bound is separately observable rather
// than one masking the other.
const MaxAuditLimit = 10000

// ListAudit returns the most recent audit records.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	return s.ListAuditFiltered(ctx, AuditFilter{Limit: limit})
}

// ListAuditFiltered returns the most recent records matching the filter.
//
// The clauses are built from fixed strings with the values bound as
// parameters, so a filter value can never reach the SQL as anything but a
// value.
func (s *Store) ListAuditFiltered(ctx context.Context, f AuditFilter) ([]AuditEntry, error) {
	// The ceiling is what keeps one request from pulling the whole log into
	// memory. An export raises the caller's limit, so it is stated here rather
	// than only in the panel.
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > MaxAuditLimit {
		limit = MaxAuditLimit
	}
	var where []string
	var args []any
	add := func(clause string, v any) {
		where = append(where, clause)
		args = append(args, v)
	}
	if f.ConnectionID != "" {
		add("connection_id = ?", f.ConnectionID)
	}
	if f.WorkspaceID != "" {
		add("workspace_id = ?", f.WorkspaceID)
	}
	if f.Tool != "" {
		add("tool = ?", f.Tool)
	}
	if f.PermissionKey != "" {
		add("permission_key = ?", f.PermissionKey)
	}
	if f.Outcome != "" {
		add("outcome = ?", f.Outcome)
	}
	if f.Since > 0 {
		add("at >= ?", f.Since)
	}
	query := `SELECT at, COALESCE(connection_id, ''), COALESCE(workspace_id, ''), tool,
	       COALESCE(permission_key, ''), COALESCE(risk, ''), args_summary, outcome,
	       COALESCE(approval_id, ''), COALESCE(duration_ms, 0), exit_code
	FROM audit`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY at DESC, id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var code sql.NullInt64
		if err := rows.Scan(&e.At, &e.ConnectionID, &e.WorkspaceID, &e.Tool, &e.PermissionKey,
			&e.Risk, &e.ArgsSummary, &e.Outcome, &e.ApprovalID, &e.DurationMS, &code); err != nil {
			return nil, err
		}
		if code.Valid {
			c := int(code.Int64)
			e.ExitCode = &c
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ----------------------------------------------------------------- cleanup

// Cleanup deletes rows that are no longer needed. Each statement carries its
// own cutoff so the intent is explicit rather than inferred from the SQL text.
func (s *Store) Cleanup(ctx context.Context) error {
	t := now()
	auditCutoff := time.Now().Add(-30 * 24 * time.Hour).Unix()
	jobCutoff := time.Now().Add(-7 * 24 * time.Hour).Unix()
	for _, c := range []struct {
		query string
		arg   int64
	}{
		{`DELETE FROM oauth_pending WHERE expires_at <= ?`, t},
		{`DELETE FROM oauth_codes WHERE expires_at <= ?`, t},
		{`DELETE FROM oauth_tokens WHERE kind = 'access' AND expires_at <= ?`, t},
		// A refresh token is deleted only once it has really expired, so a
		// link survives long idle periods.
		{`DELETE FROM oauth_tokens WHERE kind = 'refresh' AND expires_at <= ?`, t},
		{`DELETE FROM pairing_requests WHERE expires_at <= ?`, t},
		{`DELETE FROM oauth_clients WHERE expires_at <= ?`, t},
		// Decided approvals, and approvals nobody answered in time.
		{`DELETE FROM approvals WHERE status <> 'pending' AND expires_at <= ?`, t},
		{`DELETE FROM approvals WHERE status = 'pending' AND expires_at <= ?`, t},
		// Finished jobs keep their logs for a week.
		{`DELETE FROM jobs WHERE ended_at IS NOT NULL AND ended_at < ?`, jobCutoff},
		// The audit log is kept for 30 days (docs/DATA.md §4).
		{`DELETE FROM audit WHERE at < ?`, auditCutoff},
	} {
		if _, err := s.db.ExecContext(ctx, c.query, c.arg); err != nil {
			return err
		}
	}
	return nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func clientNameFromMetadata(meta string) string {
	const key = `"client_name":"`
	i := strings.Index(meta, key)
	if i < 0 {
		return ""
	}
	rest := meta[i+len(key):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}
