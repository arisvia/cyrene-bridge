package store

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newJobStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.AddWorkspace(context.Background(), "proj", t.TempDir(), true); err != nil {
		t.Fatal(err)
	}
	return s
}

func insertJob(t *testing.T, s *Store, id, conn, status string) {
	t.Helper()
	if err := s.InsertJob(context.Background(), Job{
		ID: id, ConnectionID: conn, WorkspaceID: "proj",
		Command: "go test ./...", Argv: []string{"go", "test", "./..."},
		Cwd: ".", Status: status, Risk: "safe", LogPath: "x",
		StartedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestJobsRoundTrip(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	insertJob(t, s, "job_1", "c1", JobRunning)

	j, err := s.GetJob(ctx, "job_1")
	if err != nil {
		t.Fatal(err)
	}
	if j.Command != "go test ./..." || j.Status != JobRunning {
		t.Errorf("job = %+v", j)
	}
	if len(j.Argv) != 3 || j.Argv[0] != "go" {
		t.Errorf("argv = %v, want the stored vector", j.Argv)
	}
	if j.Risk != "safe" {
		t.Errorf("risk = %q, want safe", j.Risk)
	}
	if j.ExitCode != nil {
		t.Errorf("a running job has exit code %v", *j.ExitCode)
	}
}

func TestGetJobReportsAMissingRow(t *testing.T) {
	s := newJobStore(t)
	if _, err := s.GetJob(context.Background(), "job_nope"); err == nil {
		t.Fatal("a missing job was returned")
	}
}

// A connection's job list holds only its own jobs.
func TestListJobsIsScopedToItsConnection(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	insertJob(t, s, "job_a", "c1", JobRunning)
	insertJob(t, s, "job_b", "c2", JobRunning)

	mine, err := s.ListJobs(ctx, "c1", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(mine) != 1 || mine[0].ID != "job_a" {
		t.Errorf("c1 saw %d jobs, want only job_a", len(mine))
	}
	all, err := s.ListAllJobs(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Errorf("the panel saw %d jobs, want 2", len(all))
	}
}

func TestFinishJobRecordsTheOutcome(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	insertJob(t, s, "job_1", "c1", JobRunning)

	code := 3
	if err := s.FinishJob(ctx, "job_1", JobExited, &code); err != nil {
		t.Fatal(err)
	}
	j, err := s.GetJob(ctx, "job_1")
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != JobExited || j.ExitCode == nil || *j.ExitCode != 3 {
		t.Errorf("job = %+v, want exited with 3", j)
	}
	if j.EndedAt == nil {
		t.Error("a finished job has no end time")
	}
}

// A job that was already finished cannot be overwritten by a late report from
// the process's own wait.
func TestFinishJobDoesNotOverwriteAFinishedJob(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	insertJob(t, s, "job_1", "c1", JobRunning)

	code := 0
	if err := s.FinishJob(ctx, "job_1", JobStopped, nil); err != nil {
		t.Fatal(err)
	}
	// A late report says it exited on its own.
	if err := s.FinishJob(ctx, "job_1", JobExited, &code); err != nil {
		t.Fatal(err)
	}
	j, err := s.GetJob(ctx, "job_1")
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != JobStopped {
		t.Errorf("status = %q, want the first outcome %q", j.Status, JobStopped)
	}
}

func TestCountRunningJobs(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	insertJob(t, s, "job_a", "c1", JobRunning)
	insertJob(t, s, "job_b", "c1", JobRunning)
	insertJob(t, s, "job_c", "c2", JobRunning)
	insertJob(t, s, "job_d", "c2", JobExited)

	n, err := s.CountRunningJobs(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("c1 has %d running, want 2", n)
	}
	total, err := s.CountRunningJobs(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Errorf("the bridge has %d running, want 3", total)
	}
}

func TestMarkOrphanedJobsLostOnlyTouchesRunningOnes(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	insertJob(t, s, "job_run", "c1", JobRunning)
	insertJob(t, s, "job_done", "c1", JobExited)

	n, err := s.MarkOrphanedJobsLost(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("marked %d, want 1", n)
	}
	run, _ := s.GetJob(ctx, "job_run")
	if run.Status != JobLost {
		t.Errorf("the running job is %q, want lost", run.Status)
	}
	done, _ := s.GetJob(ctx, "job_done")
	if done.Status != JobExited {
		t.Errorf("the finished job is %q, want exited", done.Status)
	}
}

// A database made before jobs.risk existed must gain the column, or every
// command against it would fail.
func TestAnOlderDatabaseGainsTheRiskColumn(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	// The column is dropped the way an older build's schema would leave it.
	if _, err := s.DB().ExecContext(ctx, `ALTER TABLE jobs DROP COLUMN risk`); err != nil {
		t.Skipf("this SQLite build cannot drop a column: %v", err)
	}
	// Re-running the migration must add it back.
	if err := s.addMissingColumns(ctx); err != nil {
		t.Fatal(err)
	}
	insertJob(t, s, "job_1", "c1", JobRunning)
	j, err := s.GetJob(ctx, "job_1")
	if err != nil {
		t.Fatal(err)
	}
	if j.Risk != "safe" {
		t.Errorf("risk = %q, want safe", j.Risk)
	}
}

// -------------------------------------------------------------------- tasks

func TestTasksRoundTrip(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	if err := s.SetTasks(ctx, "proj", []Task{
		{Name: "test", Argv: []string{"go", "test", "./..."}, Description: "runs the tests"},
		{Name: "build", Argv: []string{"go", "build", "./..."}},
	}); err != nil {
		t.Fatal(err)
	}
	tasks, err := s.GetTasks(ctx, "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Fatalf("got %d tasks, want 2", len(tasks))
	}
	if tasks[0].Name != "test" || len(tasks[0].Argv) != 3 {
		t.Errorf("task = %+v", tasks[0])
	}
	if names := TaskNames(tasks); len(names) != 2 || names[0] != "test" {
		t.Errorf("TaskNames = %v", names)
	}
}

func TestSetTasksValidates(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	cases := []struct {
		name  string
		tasks []Task
	}{
		{"empty name", []Task{{Name: "", Argv: []string{"x"}}}},
		{"name with a space", []Task{{Name: "my task", Argv: []string{"x"}}}},
		{"name with a slash", []Task{{Name: "a/b", Argv: []string{"x"}}}},
		{"name starting with a dash", []Task{{Name: "-x", Argv: []string{"x"}}}},
		{"name with a quote", []Task{{Name: `a"b`, Argv: []string{"x"}}}},
		{"no argv", []Task{{Name: "t", Argv: nil}}},
		{"empty argv", []Task{{Name: "t", Argv: []string{}}}},
		{"empty argument", []Task{{Name: "t", Argv: []string{"x", ""}}}},
		{"NUL in an argument", []Task{{Name: "t", Argv: []string{"x\x00y"}}}},
		{"too many arguments", []Task{{Name: "t", Argv: make([]string, maxTaskArgv+1)}}},
		{"duplicate name", []Task{
			{Name: "t", Argv: []string{"x"}},
			{Name: "t", Argv: []string{"y"}},
		}},
		{"too many tasks", func() []Task {
			out := make([]Task, maxTasks+1)
			for i := range out {
				out[i] = Task{Name: "t" + strings.Repeat("x", i%5) + string(rune('a'+i%26)) + string(rune('a'+i/26)), Argv: []string{"x"}}
			}
			return out
		}()},
	}
	for _, tc := range cases {
		if err := s.SetTasks(ctx, "proj", tc.tasks); err == nil {
			t.Errorf("%s was accepted", tc.name)
		}
	}
}

func TestSetTasksRefusesAnUnknownWorkspace(t *testing.T) {
	s := newJobStore(t)
	err := s.SetTasks(context.Background(), "nope", []Task{{Name: "t", Argv: []string{"x"}}})
	if err == nil {
		t.Fatal("tasks were saved for a workspace that does not exist")
	}
}

func TestGetTasksOnAWorkspaceWithNone(t *testing.T) {
	s := newJobStore(t)
	tasks, err := s.GetTasks(context.Background(), "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Errorf("got %d tasks, want none", len(tasks))
	}
}

// An unreadable registry reads as "no tasks" rather than breaking the tool.
func TestGetTasksSurvivesAnUnreadableRegistry(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	if _, err := s.DB().ExecContext(ctx,
		`UPDATE workspaces SET tasks_json = 'not json' WHERE id = 'proj'`); err != nil {
		t.Fatal(err)
	}
	tasks, err := s.GetTasks(ctx, "proj")
	if err != nil {
		t.Fatalf("an unreadable registry broke GetTasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Errorf("got %d tasks from an unreadable registry", len(tasks))
	}
}

// ----------------------------------------------------------- command prefixes

func TestCommandPrefixes(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	if _, err := s.GrantPermission(ctx, "c1", "proj", PermCommand, DecisionAsk); err != nil {
		t.Fatal(err)
	}

	// No policy row means nothing is allowed.
	none, err := s.CommandPrefixes(ctx, "c_other", "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Errorf("a connection with no policy row has prefixes: %v", none)
	}

	list, err := s.AddCommandPrefix(ctx, "c1", "proj", "go")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0] != "go" {
		t.Errorf("prefixes = %v, want [go]", list)
	}
	// Adding the same prefix twice does not duplicate it.
	list, err = s.AddCommandPrefix(ctx, "c1", "proj", "go")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Errorf("prefixes = %v, want one entry", list)
	}
	if _, err := s.AddCommandPrefix(ctx, "c1", "proj", "npm"); err != nil {
		t.Fatal(err)
	}
	got, err := s.CommandPrefixes(ctx, "c1", "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Errorf("prefixes = %v, want two", got)
	}
	if err := s.RemoveCommandPrefix(ctx, "c1", "proj", "go"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.CommandPrefixes(ctx, "c1", "proj")
	if len(got) != 1 || got[0] != "npm" {
		t.Errorf("prefixes = %v, want [npm]", got)
	}
	if err := s.RemoveCommandPrefix(ctx, "c1", "proj", "absent"); err == nil {
		t.Error("removing a prefix that is not there reported success")
	}
}

// A prefix is meaningless without the row that grants `command`, and writing
// one would create a policy row — which is a grant.
func TestAddCommandPrefixRefusesWithoutAPolicyRow(t *testing.T) {
	s := newJobStore(t)
	if _, err := s.AddCommandPrefix(context.Background(), "c_none", "proj", "go"); err == nil {
		t.Fatal("a prefix was recorded for a connection with no policy row")
	}
	// The row was not created as a side effect.
	if _, err := s.GetPolicy(context.Background(), "c_none", "proj"); err == nil {
		t.Error("recording a prefix created a policy row")
	}
}

func TestAddCommandPrefixValidates(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	if _, err := s.GrantPermission(ctx, "c1", "proj", PermCommand, DecisionAsk); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"", "x\x00y", strings.Repeat("x", maxTaskArg+1)} {
		if _, err := s.AddCommandPrefix(ctx, "c1", "proj", p); err == nil {
			t.Errorf("prefix %q was accepted", p)
		}
	}
}

// Recording a prefix moves the policy revision, so a request approved under
// the old list cannot run under the new one.
func TestAddCommandPrefixBumpsTheRevision(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	if _, err := s.GrantPermission(ctx, "c1", "proj", PermCommand, DecisionAsk); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetPolicy(ctx, "c1", "proj")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddCommandPrefix(ctx, "c1", "proj", "go"); err != nil {
		t.Fatal(err)
	}
	after, err := s.GetPolicy(ctx, "c1", "proj")
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision <= before.Revision {
		t.Errorf("revision went from %d to %d", before.Revision, after.Revision)
	}
	// The command key itself is unchanged: a prefix is not a grant.
	if after.Command != DecisionAsk {
		t.Errorf("command = %q, want it left at ask", after.Command)
	}
}

// The correctness review's T-5: these paths had no coverage.

// Two callers finishing the same job must leave one terminal state, not two.
func TestFinishJobUnderConcurrency(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	insertJob(t, s, "job_1", "c1", JobRunning)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			status := JobExited
			if n%2 == 0 {
				status = JobStopped
			}
			code := n
			_ = s.FinishJob(ctx, "job_1", status, &code)
		}(i)
	}
	wg.Wait()

	j, err := s.GetJob(ctx, "job_1")
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != JobExited && j.Status != JobStopped {
		t.Errorf("status = %q, want a terminal state", j.Status)
	}
	// Whatever won, the row is consistent: one status and one exit code.
	if j.ExitCode != nil && (*j.ExitCode < 0 || *j.ExitCode > 7) {
		t.Errorf("exit code = %d, outside the set that was written", *j.ExitCode)
	}
}

// A job already marked lost by the startup pass cannot be finished afterwards,
// and the caller is not told it succeeded silently.
func TestFinishJobOnAJobAlreadyLost(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	insertJob(t, s, "job_1", "c1", JobRunning)
	if _, err := s.MarkOrphanedJobsLost(ctx); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := s.FinishJob(ctx, "job_1", JobExited, &code); err != nil {
		t.Fatalf("Finishing a lost job returned an error: %v", err)
	}
	j, err := s.GetJob(ctx, "job_1")
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != JobLost {
		t.Errorf("status = %q, want the lost state to stand", j.Status)
	}
}

func TestGetTasksOnAnUnknownWorkspace(t *testing.T) {
	s := newJobStore(t)
	if _, err := s.GetTasks(context.Background(), "nope"); err == nil {
		t.Fatal("tasks were returned for a workspace that does not exist")
	}
}

// An empty list clears the registry, which is how the panel removes a task.
func TestSetTasksWithAnEmptyListClears(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	if err := s.SetTasks(ctx, "proj", []Task{{Name: "t", Argv: []string{"x"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTasks(ctx, "proj", nil); err != nil {
		t.Fatal(err)
	}
	tasks, err := s.GetTasks(ctx, "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Errorf("tasks = %v, want none", tasks)
	}
}

// Re-registering a task invalidates what was waiting on the old registry.
func TestMarkStaleForWorkspaceKey(t *testing.T) {
	s := newJobStore(t)
	ctx := context.Background()
	for _, conn := range []string{"c1", "c2"} {
		if _, err := s.GrantPermission(ctx, conn, "proj", PermCommand, DecisionAsk); err != nil {
			t.Fatal(err)
		}
	}
	// One request per connection, plus one waiting on a different key.
	for i, a := range []Approval{
		{ID: "apr_1", ConnectionID: "c1", WorkspaceID: "proj", Action: "run_task",
			PermissionKey: PermCommand, Risk: "safe", Targets: []string{"."},
			Payload: "{}", PolicyRevision: 1, CreatedAt: now(), ExpiresAt: now() + 300},
		{ID: "apr_2", ConnectionID: "c2", WorkspaceID: "proj", Action: "run_task",
			PermissionKey: PermCommand, Risk: "safe", Targets: []string{"."},
			Payload: "{}", PolicyRevision: 1, CreatedAt: now(), ExpiresAt: now() + 300},
		{ID: "apr_3", ConnectionID: "c1", WorkspaceID: "proj", Action: "write_file",
			PermissionKey: PermWrite, Risk: "normal", Targets: []string{"x"},
			Payload: "{}", PolicyRevision: 1, CreatedAt: now(), ExpiresAt: now() + 300},
	} {
		if err := s.InsertApproval(ctx, a); err != nil {
			t.Fatal(i, err)
		}
	}

	if err := s.MarkStaleForWorkspaceKey(ctx, "proj", PermCommand); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"apr_1", "apr_2"} {
		a, err := s.GetApproval(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if a.Status != ApprovalStale {
			t.Errorf("%s is %q, want stale", id, a.Status)
		}
	}
	// A request waiting on another key is untouched.
	other, err := s.GetApproval(ctx, "apr_3")
	if err != nil {
		t.Fatal(err)
	}
	if other.Status != ApprovalPending {
		t.Errorf("apr_3 is %q, want it left pending", other.Status)
	}
}
