package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ----------------------------------------------------------------- approvals

// Approval statuses.
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalDenied   = "denied"
	ApprovalExpired  = "expired"
	// ApprovalStale marks a request whose policy changed, or whose connection
	// was revoked, while it was waiting. It is distinct from a denial: nobody
	// said no, but the request no longer describes the permission that was
	// granted.
	ApprovalStale = "stale"
	// ApprovalExecuting marks a request that has been claimed and is being
	// carried out. It is what stops a timed-out request from running twice.
	ApprovalExecuting = "executing"
	// ApprovalFailed marks a claimed request that could not be carried out.
	ApprovalFailed = "failed"
)

// Approval decisions a panel can record. They are prefixed because the policy
// layer already owns DecisionAllow/Ask/Deny for a permission key, and the two
// meanings must not be confused: a policy decision says what happens to a
// call, an approval decision says what the owner chose for one request.
const (
	ApprovalAllowOnce    = "allow_once"
	ApprovalAllowSimilar = "allow_similar"
	ApprovalAllowAll     = "allow_all"
	ApprovalDeny         = "deny"
	ApprovalCancel       = "cancel"
)

// Approval is one request for the owner to confirm a tool call.
type Approval struct {
	ID            string   `json:"id"`
	ConnectionID  string   `json:"connection_id"`
	WorkspaceID   string   `json:"workspace_id"`
	SessionKey    string   `json:"session_key,omitempty"`
	Action        string   `json:"action"`
	PermissionKey string   `json:"permission_key"`
	Risk          string   `json:"risk"`
	Targets       []string `json:"targets"`
	// Payload carries the arguments needed to run the action once it is
	// approved. It is stored rather than held in memory so a request survives
	// the turn that created it.
	Payload string `json:"payload"`
	// Diff is what the panel shows for a write, so the owner decides on the
	// actual change rather than on a description of it.
	Diff         string   `json:"diff,omitempty"`
	Impact       string   `json:"impact,omitempty"`
	Command      string   `json:"command,omitempty"`
	Cwd          string   `json:"cwd,omitempty"`
	AllowOptions []string `json:"allow_options"`
	// PolicyRevision is the revision the request was created under. A decision
	// taken against a different revision makes the request stale.
	PolicyRevision int64  `json:"policy_revision"`
	Status         string `json:"status"`
	Decision       string `json:"decision,omitempty"`
	Result         string `json:"result,omitempty"`
	CreatedAt      int64  `json:"created_at"`
	ExpiresAt      int64  `json:"expires_at"`
	DecidedAt      int64  `json:"decided_at,omitempty"`
}

// InsertApproval stores a pending request.
func (s *Store) InsertApproval(ctx context.Context, a Approval) error {
	targets, err := json.Marshal(a.Targets)
	if err != nil {
		return fmt.Errorf("encode targets: %w", err)
	}
	options, err := json.Marshal(a.AllowOptions)
	if err != nil {
		return fmt.Errorf("encode allow options: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO approvals (id, connection_id, workspace_id, session_key, action, permission_key,
		                       risk, targets_json, payload_json, diff, impact, command, cwd,
		                       allow_options_json, policy_revision, status, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.ConnectionID, a.WorkspaceID, nullIfEmpty(a.SessionKey), a.Action, a.PermissionKey,
		a.Risk, string(targets), a.Payload, nullIfEmpty(a.Diff), nullIfEmpty(a.Impact),
		nullIfEmpty(a.Command), nullIfEmpty(a.Cwd), string(options), a.PolicyRevision,
		ApprovalPending, a.CreatedAt, a.ExpiresAt)
	return err
}

const approvalColumns = `id, connection_id, workspace_id, COALESCE(session_key, ''), action,
	permission_key, risk, targets_json, payload_json, COALESCE(diff, ''), COALESCE(impact, ''),
	COALESCE(command, ''), COALESCE(cwd, ''), allow_options_json, policy_revision, status,
	COALESCE(decision, ''), COALESCE(result_json, ''), created_at, expires_at, COALESCE(decided_at, 0)`

func scanApproval(scan func(...any) error) (Approval, error) {
	var a Approval
	var targets, options string
	if err := scan(&a.ID, &a.ConnectionID, &a.WorkspaceID, &a.SessionKey, &a.Action,
		&a.PermissionKey, &a.Risk, &targets, &a.Payload, &a.Diff, &a.Impact,
		&a.Command, &a.Cwd, &options, &a.PolicyRevision, &a.Status,
		&a.Decision, &a.Result, &a.CreatedAt, &a.ExpiresAt, &a.DecidedAt); err != nil {
		return Approval{}, err
	}
	_ = json.Unmarshal([]byte(targets), &a.Targets)
	_ = json.Unmarshal([]byte(options), &a.AllowOptions)
	if a.Targets == nil {
		a.Targets = []string{}
	}
	if a.AllowOptions == nil {
		a.AllowOptions = []string{}
	}
	return a, nil
}

// GetApproval returns one request by id.
func (s *Store) GetApproval(ctx context.Context, id string) (*Approval, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+approvalColumns+` FROM approvals WHERE id = ?`, id)
	a, err := scanApproval(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ListPendingApprovals returns the requests waiting for a decision, oldest
// first.
func (s *Store) ListPendingApprovals(ctx context.Context) ([]Approval, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+approvalColumns+` FROM approvals WHERE status = ? AND expires_at > ? ORDER BY created_at`,
		ApprovalPending, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		a, err := scanApproval(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountPendingForConnection returns how many requests one connection is
// waiting on. The queue bound is per connection, so one connection cannot fill
// every slot and starve the others.
func (s *Store) CountPendingForConnection(ctx context.Context, connectionID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM approvals WHERE connection_id = ? AND status = ? AND expires_at > ?`,
		connectionID, ApprovalPending, now()).Scan(&n)
	return n, err
}

// ErrApprovalNotPending means the request was already decided, expired or
// invalidated. The panel shows it as "no longer waiting" rather than as an
// error.
var ErrApprovalNotPending = errors.New("approval is no longer pending")

// SubscribeApproval returns a channel that is signalled when the approval
// request with id is decided or invalidated, along with an unsubscribe
// function that must be called when the waiter stops listening.
func (s *Store) SubscribeApproval(id string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.approvalMu.Lock()
	if s.approvalWaiters == nil {
		s.approvalWaiters = make(map[string][]chan struct{})
	}
	s.approvalWaiters[id] = append(s.approvalWaiters[id], ch)
	s.approvalMu.Unlock()
	return ch, func() {
		s.approvalMu.Lock()
		defer s.approvalMu.Unlock()
		list := s.approvalWaiters[id]
		for i, c := range list {
			if c == ch {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(s.approvalWaiters, id)
		} else {
			s.approvalWaiters[id] = list
		}
	}
}

func (s *Store) notifyApproval(id string) {
	s.approvalMu.Lock()
	for _, ch := range s.approvalWaiters[id] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	s.approvalMu.Unlock()
}

func (s *Store) notifyAllApprovals() {
	s.approvalMu.Lock()
	for _, list := range s.approvalWaiters {
		for _, ch := range list {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	s.approvalMu.Unlock()
}

// DecideApproval records a decision and stores the result the tool produced.
//
// The status moves from pending to the decision in one statement, so two
// concurrent decisions cannot both take effect: the second sees no rows
// changed and is told the request was no longer pending.
func (s *Store) DecideApproval(ctx context.Context, id, decision, result string, revision int64) error {
	status := ApprovalApproved
	switch decision {
	case ApprovalDeny, ApprovalCancel:
		status = ApprovalDenied
	case ApprovalAllowOnce, ApprovalAllowSimilar, ApprovalAllowAll:
		status = ApprovalApproved
	default:
		return fmt.Errorf("unknown decision %q", decision)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// A request created under an older policy revision is stale: the grant it
	// was waiting on may no longer exist, or may have been widened.
	var current int64
	err = tx.QueryRowContext(ctx,
		`SELECT policy_revision FROM approvals WHERE id = ? AND status = ? AND expires_at > ?`,
		id, ApprovalPending, now()).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrApprovalNotPending
	}
	if err != nil {
		return err
	}
	if current != revision {
		if _, err := tx.ExecContext(ctx,
			`UPDATE approvals SET status = ?, decided_at = ? WHERE id = ?`,
			ApprovalStale, now(), id); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		s.notifyApproval(id)
		return nil
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE approvals SET status = ?, decision = ?, result_json = ?, decided_at = ?
		WHERE id = ? AND status = ? AND expires_at > ?`,
		status, decision, nullIfEmpty(result), now(), id, ApprovalPending, now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrApprovalNotPending
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notifyApproval(id)
	return nil
}

// ErrAlreadyClaimed means another caller took this request to execute.
var ErrAlreadyClaimed = errors.New("approval was already claimed for execution")

// ClaimApproved moves an approved request into the executing state and returns
// it. Only one caller can win: the status change is the claim, so a request
// that timed out inside its turn and is later collected through
// approval_status cannot be carried out twice.
//
// The decision is recorded before the claim, so a claim only ever succeeds on
// a request the owner really approved.
func (s *Store) ClaimApproved(ctx context.Context, id string) (*Approval, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		UPDATE approvals SET status = 'executing'
		WHERE id = ? AND status = ? AND expires_at > ?`,
		id, ApprovalApproved, now())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrAlreadyClaimed
	}
	a, err := scanApproval(tx.QueryRowContext(ctx,
		`SELECT `+approvalColumns+` FROM approvals WHERE id = ?`, id).Scan)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &a, nil
}

// CompleteExecution stores the result of a claimed request and marks it done.
func (s *Store) CompleteExecution(ctx context.Context, id, result string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE approvals SET status = ?, result_json = ? WHERE id = ? AND status = 'executing'`,
		ApprovalApproved, nullIfEmpty(result), id)
	return err
}

// FailExecution marks a claimed request that could not be carried out.
func (s *Store) FailExecution(ctx context.Context, id, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE approvals SET status = ?, result_json = ? WHERE id = ? AND status = 'executing'`,
		ApprovalFailed, nullIfEmpty(reason), id)
	return err
}

// ExpireApprovals marks requests nobody answered in time. It is called before
// a request is read, so a tool never sees a pending request that has really
// lapsed.
func (s *Store) ExpireApprovals(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE approvals SET status = ?, decided_at = ? WHERE status = ? AND expires_at <= ?`,
		ApprovalExpired, now(), ApprovalPending, now())
	return err
}

// staleStatuses are the states a request can be in while it is still able to
// run: waiting for the owner, or approved but not yet claimed. A request that
// was already claimed is being carried out and cannot be taken back, so it is
// deliberately not included.
var staleStatuses = []string{ApprovalPending, ApprovalApproved}

// MarkStale invalidates the requests of one (connection, workspace, permission
// key) that could still run. Granting or revoking a permission has to do this,
// or a request approved under the old grant would run under the new one.
func (s *Store) MarkStale(ctx context.Context, connectionID, workspaceID, permKey string) error {
	return s.MarkStaleExcept(ctx, connectionID, workspaceID, permKey, "")
}

// MarkStaleExcept is MarkStale with one request left alone.
//
// The exclusion exists for allow_all, which both approves a request and
// widens the permission: the request being decided must survive the
// invalidation its own decision causes, or the owner is told the change was
// approved and it never runs.
func (s *Store) MarkStaleExcept(ctx context.Context, connectionID, workspaceID, permKey, exceptID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE approvals SET status = ?, decided_at = ?
		WHERE connection_id = ? AND workspace_id = ? AND permission_key = ?
		  AND status IN (?, ?) AND id <> ?`,
		ApprovalStale, now(), connectionID, workspaceID, permKey,
		staleStatuses[0], staleStatuses[1], exceptID)
	if err == nil {
		s.notifyAllApprovals()
	}
	return err
}

// MarkStaleForWorkspace invalidates every request of one (connection,
// workspace). Revoking the whole grant has to stop all of them, whatever
// permission key each was waiting on.
func (s *Store) MarkStaleForWorkspace(ctx context.Context, connectionID, workspaceID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE approvals SET status = ?, decided_at = ?
		WHERE connection_id = ? AND workspace_id = ? AND status IN (?, ?)`,
		ApprovalStale, now(), connectionID, workspaceID,
		staleStatuses[0], staleStatuses[1])
	if err == nil {
		s.notifyAllApprovals()
	}
	return err
}

// MarkStaleForWorkspaceKey invalidates every request of one workspace that
// waits on one permission key, across all connections.
//
// It exists for a change that is not per connection: re-registering a task
// changes what run_task would run for every connection, so a request approved
// against the old registry must not run against the new one.
func (s *Store) MarkStaleForWorkspaceKey(ctx context.Context, workspaceID, permKey string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE approvals SET status = ?, decided_at = ?
		WHERE workspace_id = ? AND permission_key = ? AND status IN (?, ?)`,
		ApprovalStale, now(), workspaceID, permKey, staleStatuses[0], staleStatuses[1])
	if err == nil {
		s.notifyAllApprovals()
	}
	return err
}

// MarkStaleForConnection invalidates every request of a connection.
// Revoking the connection has to stop what it was waiting to do.
func (s *Store) MarkStaleForConnection(ctx context.Context, connectionID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE approvals SET status = ?, decided_at = ?
		WHERE connection_id = ? AND status IN (?, ?)`,
		ApprovalStale, now(), connectionID, staleStatuses[0], staleStatuses[1])
	if err == nil {
		s.notifyAllApprovals()
	}
	return err
}

// -------------------------------------------------------------------- trash

// TrashEntry is one deleted file waiting to be restored.
type TrashEntry struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	OrigPath    string `json:"orig_path"`
	TrashPath   string `json:"trash_path"`
	DeletedAt   int64  `json:"deleted_at"`
}

// InsertTrash records a file that was moved to the trash.
func (s *Store) InsertTrash(ctx context.Context, t TrashEntry) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO trash (id, workspace_id, orig_path, trash_path, deleted_at) VALUES (?, ?, ?, ?, ?)`,
		t.ID, t.WorkspaceID, t.OrigPath, t.TrashPath, t.DeletedAt)
	return err
}

// ListTrash returns a workspace's trash, newest first.
func (s *Store) ListTrash(ctx context.Context, workspaceID string) ([]TrashEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, workspace_id, orig_path, trash_path, deleted_at FROM trash
		 WHERE workspace_id = ? ORDER BY deleted_at DESC, id DESC`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrashEntry
	for rows.Next() {
		var t TrashEntry
		if err := rows.Scan(&t.ID, &t.WorkspaceID, &t.OrigPath, &t.TrashPath, &t.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListAllTrash returns recent trash entries across every workspace, newest first.
func (s *Store) ListAllTrash(ctx context.Context, limit int) ([]TrashEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, workspace_id, orig_path, trash_path, deleted_at FROM trash
		 ORDER BY deleted_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrashEntry
	for rows.Next() {
		var t TrashEntry
		if err := rows.Scan(&t.ID, &t.WorkspaceID, &t.OrigPath, &t.TrashPath, &t.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetTrash returns one trash entry by id.
func (s *Store) GetTrash(ctx context.Context, id string) (*TrashEntry, error) {
	var t TrashEntry
	err := s.db.QueryRowContext(ctx,
		`SELECT id, workspace_id, orig_path, trash_path, deleted_at FROM trash WHERE id = ?`, id).
		Scan(&t.ID, &t.WorkspaceID, &t.OrigPath, &t.TrashPath, &t.DeletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// DeleteTrash removes a trash entry once the file has been restored.
func (s *Store) DeleteTrash(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM trash WHERE id = ?`, id)
	return err
}
