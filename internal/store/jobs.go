package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ---------------------------------------------------------------------- jobs
//
// A job is one command the bridge started. The row exists so a command
// outlives the tool call that started it: the call returns inside the
// foreground budget, and the owner can look at the result or stop it from the
// panel afterwards.

// Job statuses.
const (
	// JobRunning means the process is still alive.
	JobRunning = "running"
	// JobExited means the process ended on its own. ExitCode says how.
	JobExited = "exited"
	// JobStopped means stop_command or a cancelled request ended it.
	JobStopped = "stopped"
	// JobTimedOut means it ran past the timeout it was given.
	JobTimedOut = "timed_out"
	// JobLost means the bridge restarted while it was running. The process
	// tree is gone with the old process, so the row can never be completed.
	JobLost = "lost"
	// JobFailed means the command could not be started at all.
	JobFailed = "failed"
)

// Job is one command the bridge started.
type Job struct {
	ID           string `json:"id"`
	ConnectionID string `json:"connection_id"`
	WorkspaceID  string `json:"workspace_id"`
	// Command is what the owner was shown on the approval card, kept for the
	// panel and the audit trail.
	Command string `json:"command"`
	// Argv is the argument vector for a registered task; nil for a command
	// that runs through a shell.
	Argv    []string `json:"argv,omitempty"`
	Cwd     string   `json:"cwd"`
	Status  string   `json:"status"`
	Risk    string   `json:"risk,omitempty"`
	LogPath string   `json:"log_path"`
	// ExitCode is meaningful only once the job has ended.
	ExitCode  *int   `json:"exit_code,omitempty"`
	StartedAt int64  `json:"started_at"`
	EndedAt   *int64 `json:"ended_at,omitempty"`
}

const jobColumns = `id, connection_id, workspace_id, command, COALESCE(argv_json, ''),
	cwd, status, COALESCE(risk, ''), log_path, exit_code, started_at, ended_at`

func scanJob(scan func(...any) error) (Job, error) {
	var j Job
	var argv string
	var code, ended sql.NullInt64
	if err := scan(&j.ID, &j.ConnectionID, &j.WorkspaceID, &j.Command, &argv,
		&j.Cwd, &j.Status, &j.Risk, &j.LogPath, &code, &j.StartedAt, &ended); err != nil {
		return Job{}, err
	}
	if argv != "" {
		_ = json.Unmarshal([]byte(argv), &j.Argv)
	}
	if code.Valid {
		c := int(code.Int64)
		j.ExitCode = &c
	}
	if ended.Valid {
		j.EndedAt = &ended.Int64
	}
	return j, nil
}

// InsertJob records a command that is about to start.
//
// The row is written before the process starts, so a command that cannot be
// started at all still leaves a record the panel can show.
func (s *Store) InsertJob(ctx context.Context, j Job) error {
	var argv any
	if len(j.Argv) > 0 {
		b, err := json.Marshal(j.Argv)
		if err != nil {
			return fmt.Errorf("encode argv: %w", err)
		}
		argv = string(b)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO jobs (id, connection_id, workspace_id, command, argv_json, cwd,
		                  status, risk, log_path, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.ConnectionID, j.WorkspaceID, j.Command, argv, j.Cwd,
		j.Status, nullIfEmpty(j.Risk), j.LogPath, j.StartedAt)
	return err
}

// GetJob returns one job by id.
func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id)
	j, err := scanJob(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// ListJobs returns one connection's jobs, newest first. A connection only ever
// sees its own: a job id is not a way to read another connection's output.
func (s *Store) ListJobs(ctx context.Context, connectionID string, limit int) ([]Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+jobColumns+` FROM jobs WHERE connection_id = ? ORDER BY started_at DESC, id DESC LIMIT ?`,
		connectionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectJobs(rows)
}

// ListAllJobs returns every job, newest first. The panel is the owner's, so it
// sees all of them.
func (s *Store) ListAllJobs(ctx context.Context, limit int) ([]Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+jobColumns+` FROM jobs ORDER BY started_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectJobs(rows)
}

func collectJobs(rows *sql.Rows) ([]Job, error) {
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// CountRunningJobs returns how many jobs are running, for one connection and
// for the whole bridge. A zero connectionID counts every connection.
func (s *Store) CountRunningJobs(ctx context.Context, connectionID string) (int, error) {
	var n int
	var err error
	if connectionID == "" {
		err = s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM jobs WHERE status = ?`, JobRunning).Scan(&n)
	} else {
		err = s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM jobs WHERE status = ? AND connection_id = ?`,
			JobRunning, connectionID).Scan(&n)
	}
	return n, err
}

// FinishJob records how a job ended. It only moves a job that is still
// running, so a job that was already stopped cannot be overwritten by a late
// report from the process's own wait.
func (s *Store) FinishJob(ctx context.Context, id, status string, exitCode *int) error {
	var code any
	if exitCode != nil {
		code = *exitCode
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE jobs SET status = ?, exit_code = ?, ended_at = ?
		WHERE id = ? AND status = ?`,
		status, code, now(), id, JobRunning)
	return err
}

// MarkOrphanedJobsLost marks every running job as lost.
//
// It runs at startup: the process trees of the previous run went with it (the
// Windows job object is killed when its handle closes, and the POSIX process
// group dies with the bridge), so a row still saying "running" can never be
// completed and must not be shown as live.
func (s *Store) MarkOrphanedJobsLost(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET status = ?, ended_at = ? WHERE status = ?`,
		JobLost, now(), JobRunning)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// -------------------------------------------------------------------- tasks
//
// A task is an argument vector the owner registered for a workspace, so the
// model can run a known command without composing a shell string at all.

// maxTaskArgv bounds one registered task's argument vector.
const (
	maxTasks    = 32
	maxTaskArgv = 32
	maxTaskArg  = 512
)

// Task is one registered command.
type Task struct {
	Name        string   `json:"name"`
	Argv        []string `json:"argv"`
	Description string   `json:"description,omitempty"`
}

// validTaskName keeps a task name to something a model can type and an owner
// can read: letters, digits, dot, dash and underscore, starting with a letter
// or digit.
func validTaskName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// GetTasks returns the tasks registered for a workspace.
func (s *Store) GetTasks(ctx context.Context, workspaceID string) ([]Task, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT tasks_json FROM workspaces WHERE id = ?`, workspaceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if raw == "" || raw == "{}" {
		return nil, nil
	}
	var tasks []Task
	if err := json.Unmarshal([]byte(raw), &tasks); err != nil {
		// A row written by an older build, or by hand, must not break the tool
		// list: an unreadable registry reads as "no tasks".
		return nil, nil
	}
	return tasks, nil
}

// SetTasks replaces a workspace's task registry.
//
// The argument vector is the whole point of a task: it is what makes a task
// safe to run without a shell, so an empty vector or an argument carrying a
// NUL is refused rather than stored.
func (s *Store) SetTasks(ctx context.Context, workspaceID string, tasks []Task) error {
	if len(tasks) > maxTasks {
		return fmt.Errorf("at most %d tasks can be registered for one workspace", maxTasks)
	}
	seen := map[string]bool{}
	for _, t := range tasks {
		if !validTaskName(t.Name) {
			return fmt.Errorf("invalid task name %q: use letters, digits, dot, dash or underscore", t.Name)
		}
		if seen[t.Name] {
			return fmt.Errorf("task %q is registered twice", t.Name)
		}
		seen[t.Name] = true
		if len(t.Argv) == 0 {
			return fmt.Errorf("task %q has no argument vector", t.Name)
		}
		if len(t.Argv) > maxTaskArgv {
			return fmt.Errorf("task %q has %d arguments; the limit is %d", t.Name, len(t.Argv), maxTaskArgv)
		}
		for _, a := range t.Argv {
			if a == "" {
				return fmt.Errorf("task %q has an empty argument", t.Name)
			}
			if len(a) > maxTaskArg {
				return fmt.Errorf("task %q has an argument longer than %d bytes", t.Name, maxTaskArg)
			}
			for i := 0; i < len(a); i++ {
				if a[i] == 0 {
					return fmt.Errorf("task %q has an argument containing a NUL byte", t.Name)
				}
			}
		}
		if len(t.Description) > maxTaskArg {
			return fmt.Errorf("task %q has a description longer than %d bytes", t.Name, maxTaskArg)
		}
	}
	raw, err := json.Marshal(tasks)
	if err != nil {
		return fmt.Errorf("encode tasks: %w", err)
	}
	if string(raw) == "null" {
		raw = []byte("[]")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE workspaces SET tasks_json = ? WHERE id = ?`, string(raw), workspaceID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// TaskNames returns just the names, for the workspace report.
func TaskNames(tasks []Task) []string {
	if len(tasks) == 0 {
		return nil
	}
	out := make([]string, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, t.Name)
	}
	return out
}

// ------------------------------------------------------- command prefixes

// CommandPrefixes returns the command prefixes the owner has allowed for
// (connection, workspace) through "allow similar".
func (s *Store) CommandPrefixes(ctx context.Context, connectionID, workspaceID string) ([]string, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT command_allow_prefixes FROM policies WHERE connection_id = ? AND workspace_id = ?`,
		connectionID, workspaceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		// No policy row is deny-all, so there is nothing allowed either.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if raw == "" || raw == "[]" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, nil
	}
	return out, nil
}

// AddCommandPrefix records a prefix the owner allowed, and returns the list as
// it now stands.
//
// It does not touch the `command` decision: "allow similar" widens which
// commands skip the card, it never turns the permission key itself to allow.
func (s *Store) AddCommandPrefix(ctx context.Context, connectionID, workspaceID, prefix string) ([]string, error) {
	if prefix == "" {
		return nil, errors.New("a command prefix cannot be empty")
	}
	if len(prefix) > maxTaskArg {
		return nil, fmt.Errorf("a command prefix cannot be longer than %d bytes", maxTaskArg)
	}
	for i := 0; i < len(prefix); i++ {
		if prefix[i] == 0 {
			return nil, errors.New("a command prefix cannot contain a NUL byte")
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var raw string
	err = tx.QueryRowContext(ctx,
		`SELECT command_allow_prefixes FROM policies WHERE connection_id = ? AND workspace_id = ?`,
		connectionID, workspaceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		// A prefix is meaningless without the row that grants `command`, and
		// writing one would create a policy row, which is a grant. Refuse.
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var list []string
	if raw != "" && raw != "[]" {
		_ = json.Unmarshal([]byte(raw), &list)
	}
	for _, p := range list {
		if p == prefix {
			return list, nil
		}
	}
	if len(list) >= maxTasks {
		return nil, fmt.Errorf("at most %d command prefixes can be allowed for one workspace", maxTasks)
	}
	list = append(list, prefix)
	encoded, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	// The revision moves with the prefix list: a request approved under the
	// old list must not run under the new one.
	if _, err := tx.ExecContext(ctx, `
		UPDATE policies SET command_allow_prefixes = ?, revision = revision + 1, updated_at = ?
		WHERE connection_id = ? AND workspace_id = ?`,
		string(encoded), now(), connectionID, workspaceID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return list, nil
}

// RemoveCommandPrefix drops one allowed prefix.
func (s *Store) RemoveCommandPrefix(ctx context.Context, connectionID, workspaceID, prefix string) error {
	list, err := s.CommandPrefixes(ctx, connectionID, workspaceID)
	if err != nil {
		return err
	}
	out := make([]string, 0, len(list))
	for _, p := range list {
		if p != prefix {
			out = append(out, p)
		}
	}
	if len(out) == len(list) {
		return ErrNotFound
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE policies SET command_allow_prefixes = ?, revision = revision + 1, updated_at = ?
		WHERE connection_id = ? AND workspace_id = ?`,
		string(encoded), now(), connectionID, workspaceID)
	return err
}
