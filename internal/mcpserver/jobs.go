package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/proc"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
)

// Limits on what may be running at once.
const (
	// maxJobsPerConnection bounds the jobs one connection may have running.
	// Three is enough for a build, its tests and a watcher; a connection that
	// wants more is looping, and a loop of background jobs is how a machine
	// runs out of memory.
	maxJobsPerConnection = 3
	// maxJobsGlobal bounds the jobs the whole bridge has running, so one
	// connection cannot use every slot its own limit would otherwise leave.
	maxJobsGlobal = 10
	// defaultCommandTimeout is how long a command may hold the foreground
	// before it is moved to the background. It sits inside the 45 second tool
	// budget with room for the result to be assembled and returned.
	defaultCommandTimeout = 30 * time.Second
	// maxCommandTimeout is the longest foreground window a caller may ask for.
	// It is a window, not a limit on the command: work that needs longer is
	// started in the background and collected through command_status.
	maxCommandTimeout = 40 * time.Second
	// maxJobLifetime is the absolute ceiling on one command, foreground or
	// background. Without it a command that never ends holds a concurrency
	// slot forever, and three of them starve every other connection of the
	// global slots. A job that reaches it is ended and reported as timed out,
	// not as one the owner stopped.
	maxJobLifetime = 30 * time.Minute
	// maxRunLogBytes is the size each stream is cut down to once the command
	// has ended.
	maxRunLogBytes = 64 << 10
	// maxRunLogHardBytes ends a command whose output has passed it. The
	// command writes to the file directly, so the log cannot be compacted
	// while it runs; a command printing this much is not producing output a
	// model can use, and leaving it running would fill the disk the bridge's
	// own database lives on.
	maxRunLogHardBytes = 8 << 20
	// maxTailBytes bounds what command_status hands back at once.
	maxTailBytes = 32 << 10
	// runLogMaxAgeDays is how long a finished job's logs are kept.
	runLogMaxAgeDays = 7
)

// errJobLimit is returned when a connection or the bridge is at its limit.
var errJobLimit = errors.New("too many commands are already running")

// errJobNotRunning is returned when a job id names nothing this process holds.
var errJobNotRunning = errors.New("that command is not running")

// runningJob is one command this process is holding.
type runningJob struct {
	id      string
	connID  string
	project string
	// command is what the owner saw on the card, kept for display and audit.
	command string
	argv    []string
	cwd     string
	risk    string

	tree   *proc.Tree
	stdout *ringLog
	stderr *ringLog

	startedAt time.Time

	// done is closed once the process has ended and the row has been updated.
	// Everything below it is written before the close, so a reader that has
	// seen the channel closed may read them without a lock.
	done     chan struct{}
	exitCode int
	waitErr  error

	// stopReason records why the job was ended early, so a command the owner
	// stopped is not reported as one that failed on its own.
	stopMu     sync.Mutex
	stopReason string
	// exceededLifetime is set by the watchdog when the job ran past the
	// lifetime ceiling. It is distinct from a stop the owner asked for.
	exceededLifetime bool
}

func (j *runningJob) requestStop(reason string) {
	j.stopMu.Lock()
	if j.stopReason == "" {
		j.stopReason = reason
	}
	j.stopMu.Unlock()
	_ = j.tree.Kill()
}

func (j *runningJob) stoppedReason() string {
	j.stopMu.Lock()
	defer j.stopMu.Unlock()
	return j.stopReason
}

func (j *runningJob) markTimedOut() {
	j.stopMu.Lock()
	j.exceededLifetime = true
	j.stopMu.Unlock()
}

func (j *runningJob) timedOut() bool {
	j.stopMu.Lock()
	defer j.stopMu.Unlock()
	return j.exceededLifetime
}

// ended reports whether the process has finished. It is the non-blocking form
// of waiting on done.
func (j *runningJob) ended() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// jobRegistry holds the commands this process is running.
//
// It exists because a job outlives the tool call that started it: the call
// returns inside the foreground budget while the process keeps going. The
// registry is what lets command_status and stop_command find that process
// again, and what guarantees it is ended when the bridge shuts down.
type jobRegistry struct {
	mu   sync.Mutex
	jobs map[string]*runningJob
	// starting counts the jobs being built right now. A job is published only
	// once it is complete, so without this count two concurrent starts would
	// both see room for the last slot.
	starting int
}

func newJobRegistry() *jobRegistry {
	return &jobRegistry{jobs: map[string]*runningJob{}}
}

// randomJobID returns the id a job is recorded under. It is random rather than
// sequential so a connection cannot guess another connection's job id.
func randomJobID() (string, error) {
	hex, err := util.RandomHex(16)
	if err != nil {
		return "", err
	}
	return "job_" + hex, nil
}

// startOptions describe a command to run.
type startOptions struct {
	ConnID  string
	Project string
	// Command is what the owner saw on the card, for display and audit.
	Command string
	// Argv is the argument vector. A shell command is turned into one by
	// shellArgv, so nothing below this point knows about shells.
	Argv []string
	// Dir is the resolved working directory, already checked by the guard.
	Dir  string
	Risk string
	// Timeout is how long the caller will wait in the foreground. It does not
	// limit the command: a command still running when the window closes is
	// moved to the background.
	Timeout time.Duration
}

// startJob begins a command and returns it.
//
// The registry slot is taken before the process starts and released if the
// start fails, so a connection cannot exceed its limit by starting commands
// that fail, and two concurrent calls cannot both see room for one job.
func (s *Server) startJob(ctx context.Context, opts startOptions) (*runningJob, error) {
	if len(opts.Argv) == 0 || opts.Argv[0] == "" {
		return nil, errors.New("the command is empty")
	}

	id, err := randomJobID()
	if err != nil {
		return nil, err
	}

	// The slot is reserved before the process starts, so two concurrent calls
	// cannot both see room for one job. A reservation is a count, not a job:
	// nothing is published until the job is complete.
	s.jobs.mu.Lock()
	perConn := 0
	for _, j := range s.jobs.jobs {
		if j.connID == opts.ConnID {
			perConn++
		}
	}
	total := len(s.jobs.jobs)
	pendingStarts := s.jobs.starting
	switch {
	case perConn+pendingStarts >= maxJobsPerConnection:
		s.jobs.mu.Unlock()
		return nil, fmt.Errorf("%w: this connection already has %d running",
			errJobLimit, perConn)
	case total+pendingStarts >= maxJobsGlobal:
		s.jobs.mu.Unlock()
		return nil, fmt.Errorf("%w: the bridge already has %d running",
			errJobLimit, total)
	}
	s.jobs.starting++
	s.jobs.mu.Unlock()

	// releaseSlot gives back the reservation taken above.
	releaseSlot := func() {
		s.jobs.mu.Lock()
		s.jobs.starting--
		s.jobs.mu.Unlock()
	}

	stdoutPath, stderrPath := runLogPaths(s.cfg.DataDir, id)
	job := &runningJob{
		id:        id,
		connID:    opts.ConnID,
		project:   opts.Project,
		command:   opts.Command,
		argv:      opts.Argv,
		cwd:       opts.Dir,
		risk:      opts.Risk,
		startedAt: time.Now(),
		done:      make(chan struct{}),
	}

	// The row is written before the process starts, so a command that cannot
	// be started still leaves a record the panel can show.
	if err := s.store.InsertJob(ctx, store.Job{
		ID:           id,
		ConnectionID: opts.ConnID,
		WorkspaceID:  opts.Project,
		Command:      opts.Command,
		Argv:         opts.Argv,
		Cwd:          opts.Dir,
		Status:       store.JobRunning,
		Risk:         opts.Risk,
		LogPath:      stdoutPath,
		StartedAt:    job.startedAt.Unix(),
	}); err != nil {
		releaseSlot()
		return nil, fmt.Errorf("the command could not be recorded: %w", err)
	}

	out, err := openRingLog(stdoutPath, maxRunLogBytes)
	if err != nil {
		_ = s.store.FinishJob(ctx, id, store.JobFailed, nil)
		releaseSlot()
		return nil, fmt.Errorf("the command's output could not be captured: %w", err)
	}
	errFile, err := openRingLog(stderrPath, maxRunLogBytes)
	if err != nil {
		_ = out.Close()
		_ = s.store.FinishJob(ctx, id, store.JobFailed, nil)
		releaseSlot()
		return nil, fmt.Errorf("the command's output could not be captured: %w", err)
	}

	tree, err := proc.Start(opts.Argv, proc.Options{
		Dir: opts.Dir,
		Env: s.commandEnv(ctx, opts.Project),
		// File handles, not writers: a pipe would make the wait depend on
		// every descendant closing it (see internal/proc Options).
		Stdout: out.File(),
		Stderr: errFile.File(),
	})
	if err != nil {
		_ = out.Close()
		_ = errFile.Close()
		_ = s.store.FinishJob(ctx, id, store.JobFailed, nil)
		releaseSlot()
		return nil, fmt.Errorf("the command could not be started: %w", err)
	}

	// Every field is set before the job is published. Publishing a job whose
	// tree was still nil made a concurrent stop — a panel revocation, or
	// shutdown — dereference nil and take the whole process down with it.
	job.stdout = out
	job.stderr = errFile
	job.tree = tree

	s.jobs.mu.Lock()
	s.jobs.starting--
	s.jobs.jobs[id] = job
	s.jobs.mu.Unlock()

	go s.supervise(job)
	return job, nil
}

// supervise waits for a job's process and records how it ended.
//
// It runs on its own goroutine because a job outlives the tool call that
// started it, and because that call's context is cancelled when it returns —
// using it here would mark every command as failed the moment the model got
// its answer.
func (s *Server) supervise(job *runningJob) {
	// A background context: this work must finish even though the tool call
	// that started the job is long gone.
	ctx := context.Background()

	// A job has a lifetime ceiling as well as a foreground window. Without one
	// a command that never ends holds a concurrency slot forever, and a
	// connection that starts three of them starves every other connection of
	// the global slots. The ceiling is enforced here rather than in the tool
	// call, because a background job has no tool call left to enforce it.
	watchdog := time.AfterFunc(maxJobLifetime, func() {
		job.requestStop("it ran past the maximum lifetime")
		job.markTimedOut()
	})
	defer watchdog.Stop()

	// The command writes to its log files directly, so a log cannot be
	// compacted while it runs. A command that has printed far past what a
	// model could read is ended instead: leaving it running would fill the
	// disk the bridge's own database lives on, and its output is already
	// unusable.
	stopOutput := make(chan struct{})
	go s.watchOutput(job, stopOutput)
	defer close(stopOutput)

	code, waitErr := job.tree.Wait()
	job.exitCode = code
	job.waitErr = waitErr

	// The tree handle is released after the wait. On Windows closing the job
	// object is what kills anything still inside it, so a command that spawned
	// a daemon would otherwise leave it running.
	_ = job.tree.Release()

	// The logs are cut down to the ring size now that the command has ended.
	// This is done by rewriting rather than by intercepting writes, because
	// the command wrote to the file handles directly.
	_ = job.stdout.Finalize()
	_ = job.stderr.Finalize()
	_ = job.stdout.Close()
	_ = job.stderr.Close()

	status := store.JobExited
	switch {
	case job.timedOut():
		status = store.JobTimedOut
	case job.stoppedReason() != "" || code < 0:
		// A negative code means the process was ended by a signal rather than
		// exiting on its own, which is not the same as "exited with -1".
		status = store.JobStopped
	}
	var exit *int
	if code >= 0 {
		exit = &code
	}
	if err := s.store.FinishJob(ctx, job.id, status, exit); err != nil {
		// The row would stay "running" for a job that has ended, and the next
		// start would mark it lost. That is worth saying out loud rather than
		// leaving the panel to show a command that is not there.
		slog.Warn("a finished job could not be recorded", "job", job.id, "status", status, "err", err)
	}

	s.jobs.mu.Lock()
	delete(s.jobs.jobs, job.id)
	s.jobs.mu.Unlock()
	close(job.done)

	if s.events != nil {
		s.events.Publish("job_finished", map[string]any{
			"id": job.id, "status": status, "exit_code": code,
			"connection_id": job.connID, "workspace_id": job.project,
		})
	}
}

// watchOutput ends a job whose output has passed the hard ceiling.
//
// It polls rather than hooking the write, because the command writes to the
// file handle directly — that is what keeps the wait from depending on a
// descendant closing a pipe. Polling a size every couple of seconds is enough:
// the ceiling exists to stop a command filling the disk, not to bound a byte.
func (s *Server) watchOutput(job *runningJob, stop <-chan struct{}) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-job.done:
			return
		case <-ticker.C:
			size := job.stdout.Size() + job.stderr.Size()
			if size > maxRunLogHardBytes {
				job.requestStop("it printed far more than a command's output can usefully be")
				job.markTimedOut()
				return
			}
		}
	}
}

// runningJobFor returns a running job by id, for the connection that started
// it. A job belonging to another connection is not found, so a job id is not a
// way to read or stop someone else's command.
func (s *Server) runningJobFor(connID, id string) (*runningJob, bool) {
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	j, ok := s.jobs.jobs[id]
	if !ok || j.connID != connID {
		return nil, false
	}
	return j, true
}

// stopJob ends a running job and waits for it to be gone.
//
// The wait matters: stop_command must not report "stopped" while the process
// tree is still alive, or the owner is told the command is gone when it is
// still writing files.
func (s *Server) stopJob(id, reason string) error {
	s.jobs.mu.Lock()
	job, ok := s.jobs.jobs[id]
	s.jobs.mu.Unlock()
	if !ok {
		return errJobNotRunning
	}
	job.requestStop(reason)
	select {
	case <-job.done:
		return nil
	case <-time.After(10 * time.Second):
		// The tree was killed; if the wait has not returned by now the process
		// handle itself is stuck, and reporting success would be a lie.
		return errors.New("the command was told to stop but did not finish ending")
	}
}

// stopAllJobs ends every running job. It runs at shutdown, so a command cannot
// outlive the bridge that started it.
func (s *Server) stopAllJobs() {
	s.jobs.mu.Lock()
	jobs := make([]*runningJob, 0, len(s.jobs.jobs))
	for _, j := range s.jobs.jobs {
		jobs = append(jobs, j)
	}
	s.jobs.mu.Unlock()
	for _, j := range jobs {
		j.requestStop("the bridge is shutting down")
	}
	// Each job is waited for in turn. One that does not end within the window
	// is named rather than passed over: its row would otherwise stay
	// "running" until the next start marks it lost, and the panel would show
	// a command that is not there.
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-time.After(5 * time.Second):
			slog.Warn("a command did not end before shutdown", "job", j.id, "command", j.command)
		}
	}
}

// jobReport is what a command's result looks like to the model.
type jobReport struct {
	JobID   string   `json:"job_id"`
	Status  string   `json:"status"`
	Command string   `json:"command"`
	Argv    []string `json:"argv,omitempty"`
	Cwd     string   `json:"cwd"`
	Risk    string   `json:"risk,omitempty"`
	// ExitCode is present once the command has ended.
	ExitCode *int `json:"exit_code,omitempty"`
	// Stdout and Stderr are the tails of the two streams, kept apart so a
	// warning is not mistaken for the command's result.
	Stdout string `json:"stdout,omitempty"`
	Stderr string `json:"stderr,omitempty"`
	// Truncated says the output was cut, so a partial result is not read as a
	// complete one.
	Truncated bool `json:"truncated,omitempty"`
	// Backgrounded says the command is still running and this is its output so
	// far. Without it a model reads an empty stdout as "the command printed
	// nothing" when in fact it has not finished.
	Backgrounded bool   `json:"backgrounded,omitempty"`
	StartedAt    string `json:"started_at"`
	EndedAt      string `json:"ended_at,omitempty"`
	DurationMS   int64  `json:"duration_ms,omitempty"`
	NextStep     string `json:"next_step,omitempty"`
}

// buildJobReport assembles a running job's result, reading the log tails.
func (s *Server) buildJobReport(j *runningJob, tailBytes int64) jobReport {
	stdoutPath, stderrPath := runLogPaths(s.cfg.DataDir, j.id)
	out, outSize, _ := readTail(stdoutPath, tailBytes)
	errText, errSize, _ := readTail(stderrPath, tailBytes)
	out = s.redactOutput(context.Background(), out)
	errText = s.redactOutput(context.Background(), errText)

	rep := jobReport{
		JobID:     j.id,
		Command:   j.command,
		Argv:      j.argv,
		Cwd:       j.cwd,
		Risk:      j.risk,
		Stdout:    out,
		Stderr:    errText,
		StartedAt: j.startedAt.UTC().Format(time.RFC3339),
	}
	// The log is truncated either because the tail asked for less than there
	// is, or because the ring discarded older output.
	if outSize > tailBytes || j.stdout.Dropped() > 0 {
		rep.Truncated = true
	}
	if errSize > tailBytes || j.stderr.Dropped() > 0 {
		rep.Truncated = true
	}

	if j.ended() {
		rep.Status = store.JobExited
		switch {
		case j.timedOut():
			// The lifetime ceiling or the output ceiling ended it. The row
			// says timed_out, and a tool that said "stopped" would make the
			// model think the owner stopped it.
			rep.Status = store.JobTimedOut
		case j.stoppedReason() != "" || j.exitCode < 0:
			rep.Status = store.JobStopped
		}
		if j.exitCode >= 0 {
			code := j.exitCode
			rep.ExitCode = &code
		}
		rep.EndedAt = time.Now().UTC().Format(time.RFC3339)
	} else {
		rep.Status = store.JobRunning
		rep.Backgrounded = true
		rep.NextStep = "The command is still running. Call command_status with this job_id to see its " +
			"output so far, or stop_command to end it. Do not start it again."
	}
	rep.DurationMS = time.Since(j.startedAt).Milliseconds()
	return rep
}

// buildStoredJobReport assembles the result of a job that is no longer in the
// registry, from its row and whatever is left of its logs.
//
// A job that is gone from the registry but whose row says running was orphaned
// by a restart; the store marks those lost at startup, so a row that still
// says running here means the startup pass has not happened and the job is
// treated as lost rather than live.
func (s *Server) buildStoredJobReport(j store.Job, tailBytes int64) jobReport {
	stdoutPath, stderrPath := runLogPaths(s.cfg.DataDir, j.ID)
	out, outSize, _ := readTail(stdoutPath, tailBytes)
	errText, errSize, _ := readTail(stderrPath, tailBytes)
	out = s.redactOutput(context.Background(), out)
	errText = s.redactOutput(context.Background(), errText)

	status := j.Status
	if status == store.JobRunning {
		status = store.JobLost
	}
	rep := jobReport{
		JobID:     j.ID,
		Status:    status,
		Command:   j.Command,
		Argv:      j.Argv,
		Cwd:       j.Cwd,
		Risk:      j.Risk,
		ExitCode:  j.ExitCode,
		Stdout:    out,
		Stderr:    errText,
		StartedAt: time.Unix(j.StartedAt, 0).UTC().Format(time.RFC3339),
	}
	if outSize > tailBytes || errSize > tailBytes {
		rep.Truncated = true
	}
	if j.EndedAt != nil {
		rep.EndedAt = time.Unix(*j.EndedAt, 0).UTC().Format(time.RFC3339)
		rep.DurationMS = (*j.EndedAt - j.StartedAt) * 1000
	}
	return rep
}

// waitForeground waits for a job for at most window, then reports.
//
// A command still running when the window closes is not an error: it is moved
// to the background and its output so far is returned, so the model can carry
// on and collect the rest through command_status.
func (s *Server) waitForeground(ctx context.Context, job *runningJob, window time.Duration) jobReport {
	if window <= 0 {
		return s.buildJobReport(job, maxTailBytes)
	}
	timer := time.NewTimer(window)
	defer timer.Stop()
	select {
	case <-job.done:
	case <-timer.C:
	case <-ctx.Done():
		// The tool call was cancelled. The command keeps running: a cancelled
		// call is not the owner saying to stop the command.
	}
	return s.buildJobReport(job, maxTailBytes)
}

// minimalCommandEnv is the complete environment handed to a command.
//
// The bridge's own environment is deliberately not inherited: it can hold the
// panel password, the DCR token and a Cloudflare API token, and a command that
// prints its environment would hand all of them to the model.
//
// The state directory is deliberately not named either. It holds the panel
// password in clear text, the HMAC key that signs a panel session, the token
// hashes and every other connection's command output, and a command has no
// legitimate reason to know where it is. Handing a command its path was a way
// of offering all of it.
//
// HOME and USERPROFILE are passed because almost every build tool needs them
// to find a module cache or a toolchain. What that opens is the user's own
// home directory, which is the same thing the command could reach by
// absolute path; the line this draws is between the user's files and the
// bridge's own secrets.
func minimalCommandEnv() []string {
	env := []string{
		"PATH=" + safePath(),
		"LC_ALL=C",
		// Stops cmd.exe resolving a command name from the working directory,
		// which is chosen by the model and is often a cloned repository. It
		// is harmless on POSIX, where no shell reads it.
		noCwdLookup,
	}
	for _, k := range []string{
		"SYSTEMROOT", "SystemRoot", "COMSPEC", "TEMP", "TMP", "TMPDIR",
		"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "PROGRAMFILES",
		"ProgramFiles", "ProgramData", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE",
	} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// commandEnv builds the subprocess environment for a workspace by combining
// minimalCommandEnv, startup <data-dir>/.env runtime variables, and
// owner-configured panel secrets (panel secrets win on key collision).
func (s *Server) commandEnv(ctx context.Context, workspaceID string) []string {
	env := minimalCommandEnv()
	if len(s.runtimeEnv) > 0 {
		for k, v := range s.runtimeEnv {
			// PATH is merged at startup via ApplyProcessPath and filtered by safePath().
			if strings.EqualFold(k, "PATH") {
				continue
			}
			env = setEnvVar(env, k, v)
		}
	}
	if s.store != nil {
		if vars, err := s.store.ResolveEnvVars(ctx, workspaceID); err == nil && len(vars) > 0 {
			for _, ev := range vars {
				env = setEnvVar(env, ev.Key, ev.Value)
			}
		}
	}
	return env
}

// setEnvVar updates an existing key in env (case-insensitively on Windows) or
// appends KEY=VALUE when absent, preventing duplicate entries.
func setEnvVar(env []string, key, val string) []string {
	for i, kv := range env {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		existing := kv[:eq]
		if (runtime.GOOS == "windows" && strings.EqualFold(existing, key)) || existing == key {
			env[i] = key + "=" + val
			return env
		}
	}
	return append(env, key+"="+val)
}

// redactOutput scrubs any owner-configured secret values from command output.
func (s *Server) redactOutput(ctx context.Context, text string) string {
	if text == "" || s.store == nil {
		return text
	}
	secrets, err := s.store.AllSecretValues(ctx)
	if err != nil || len(secrets) == 0 {
		return text
	}
	return store.RedactText(text, secrets)
}

// safePath is the bridge's PATH with relative entries removed.
//
// A relative entry resolves against the working directory, and the working
// directory is chosen by the model. With one in PATH, a file planted in a
// cloned repository — which the model can write with write_file, and which a
// clone can already contain — would be found before the real tool and run in
// place of it. Windows resolves the current directory before PATH regardless,
// which is why commands go through the shell's own resolution only for names
// the classifier has seen; see shellArgv.
func safePath() string {
	sep := string(os.PathListSeparator)
	var kept []string
	for _, entry := range strings.Split(os.Getenv("PATH"), sep) {
		entry = strings.TrimSpace(entry)
		if entry == "" || !filepath.IsAbs(entry) {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, sep)
}

// shellArgv turns a command string into an argument vector that runs it
// through the platform's shell.
//
// run_command takes a string because that is what a model naturally writes,
// and a shell is what reads it. Everything else in this build runs argv: a
// shell would be a second place where a command's text and its effect differ.
func shellArgv(command string) ([]string, error) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil, errors.New("the command is empty")
	}
	if strings.ContainsRune(trimmed, 0) {
		return nil, errors.New("the command contains a NUL byte, which no process can receive")
	}
	if filepath.Separator == '\\' {
		// /d disables AutoRun, so a command cannot be prefixed by something the
		// machine's own registry settings added.
		//
		// /s is deliberately not used. With /s, cmd.exe strips the first and
		// last quote of the command string before running it, so a command
		// that is one quoted path — "C:\Program Files\Go\bin\go.exe" test —
		// loses the quotes it needs and fails with "'C:\Program' is not
		// recognized". Without /s, cmd.exe keeps a quoted first token intact
		// and still runs a chain of commands as one line.
		return []string{"cmd", "/d", "/c", trimmed}, nil
	}
	return []string{"/bin/sh", "-c", trimmed}, nil
}

// noCwdLookup is what stops cmd.exe resolving a command name from the working
// directory before it searches PATH.
//
// By default cmd.exe looks in the current directory first, and the current
// directory is chosen by the model and is often a cloned repository. A
// `go.bat` sitting in a repository would then run instead of the toolchain,
// while the approval card said "go test ./..." and classified it safe. The
// variable is read by cmd.exe itself, so it has to be in the command's own
// environment.
const noCwdLookup = "NoDefaultCurrentDirectoryInExePath=1"

// StopJob ends a command and its whole process tree, and returns once they
// are gone. It is what the panel's stop button calls, so the panel does not
// need to own process handles.
func (s *Server) StopJob(id, reason string) error {
	return s.stopJob(id, reason)
}

// JobLogTail returns the end of a job's two streams and their full sizes, for
// the panel's log view.
func (s *Server) JobLogTail(id string, tailBytes int64) (stdout, stderr string, outSize, errSize int64, err error) {
	stdoutPath, stderrPath := runLogPaths(s.cfg.DataDir, id)
	out, outSize, err := readTail(stdoutPath, tailBytes)
	if err != nil {
		return "", "", 0, 0, err
	}
	errText, errSize, err := readTail(stderrPath, tailBytes)
	if err != nil {
		return "", "", 0, 0, err
	}
	out = s.redactOutput(context.Background(), out)
	errText = s.redactOutput(context.Background(), errText)
	return out, errText, outSize, errSize, nil
}

// Close stops every running command. The bridge calls it at shutdown so a
// command cannot outlive the process that started it.
func (s *Server) Close() { s.stopAllJobs() }

// StopJobsForConnection ends every command one connection is running, and
// returns how many it ended.
//
// It is what the panel calls when a connection is revoked. The connection's
// tokens are gone by then, so it cannot be told to stop what it started, and a
// build left running would keep writing to the owner's files with nobody able
// to reach it through the connection that owns it.
func (s *Server) StopJobsForConnection(connectionID, reason string) int {
	return s.stopJobsWhere(func(j *runningJob) bool { return j.connID == connectionID }, reason)
}

// StopJobsForWorkspace ends every command one connection is running in one
// workspace, and returns how many it ended.
func (s *Server) StopJobsForWorkspace(connectionID, workspaceID, reason string) int {
	return s.stopJobsWhere(func(j *runningJob) bool {
		return j.connID == connectionID && j.project == workspaceID
	}, reason)
}

// stopJobsWhere ends the jobs a predicate selects.
//
// The jobs are stopped concurrently: each stop waits for its tree to be gone,
// and doing them one after another would make revoking a connection with
// three commands take three times as long as the slowest one.
func (s *Server) stopJobsWhere(match func(*runningJob) bool, reason string) int {
	s.jobs.mu.Lock()
	var targets []*runningJob
	for _, j := range s.jobs.jobs {
		if match(j) {
			targets = append(targets, j)
		}
	}
	s.jobs.mu.Unlock()

	var wg sync.WaitGroup
	for _, j := range targets {
		wg.Add(1)
		go func(job *runningJob) {
			defer wg.Done()
			job.requestStop(reason)
			select {
			case <-job.done:
			case <-time.After(10 * time.Second):
			}
		}(j)
	}
	wg.Wait()
	return len(targets)
}
