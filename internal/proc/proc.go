// Package proc starts a command so that its whole process tree can be ended
// at once.
//
// Ending a command is not the same as ending a process. `go test ./...`
// compiles and then runs test binaries; killing the `go` process leaves those
// children running, holding ports and files, and the owner is told the command
// stopped when it did not. A Tree therefore owns the OS facility that reaches
// the descendants — a job object on Windows, a process group on POSIX — and
// Kill ends everything that was started beneath it.
package proc

import (
	"errors"
	"os"
	"os/exec"
	"sync"
)

// Options describe how to start a command.
type Options struct {
	// Dir is the working directory. The caller is responsible for having
	// resolved it through the workspace guard; this package does not check it.
	Dir string
	// Env is the complete environment. It is not merged with the bridge's own,
	// so a secret in the bridge's environment cannot leak into a command.
	Env []string
	// Stdout and Stderr are files the command writes to directly.
	//
	// They are *os.File rather than io.Writer on purpose. Given an io.Writer
	// that is not a file, os/exec creates a pipe and a goroutine to copy from
	// it, and cmd.Wait waits for that goroutine — which waits for every
	// process holding the write end to close it. A command that leaves a
	// background child behind would then never be waited for: the job would
	// stay running forever, hold a concurrency slot forever, and on Windows
	// its job object would never be released, so kill-on-close would never
	// fire. Measured: a parent that exits while a grandchild still holds
	// stdout blocks Wait indefinitely through a pipe and returns in 30ms
	// through a file.
	Stdout *os.File
	Stderr *os.File
}

// Tree is a started command together with the handle that ends its whole
// process tree.
type Tree struct {
	cmd *exec.Cmd

	// kill ends the tree. It is idempotent and safe to call concurrently with
	// Wait.
	kill func() error
	// close releases the tree handle. On Windows the job object kills the tree
	// when its handle closes, so this is also the last-resort cleanup.
	close func() error

	once     sync.Once
	killErr  error
	closed   sync.Once
	closeErr error
}

// ErrEmptyArgv is returned when there is nothing to run.
var ErrEmptyArgv = errors.New("no command to run")

// Start starts argv and attaches it to a tree handle before it can run.
//
// The process is created suspended on Windows and resumed only once it is
// inside the job object. Without that step there is a window between the
// process existing and being assigned, and a command that spawns a child in
// that window leaves that child outside the tree — which is exactly the
// leftover this package exists to prevent.
func Start(argv []string, opts Options) (*Tree, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, ErrEmptyArgv
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = opts.Dir
	cmd.Env = opts.Env
	cmd.Stdout = opts.Stdout
	cmd.Stderr = opts.Stderr
	// The tree is the only thing that ends this command. exec.CommandContext
	// would kill the direct process on cancellation and leave its children,
	// which is the behaviour this package replaces.
	t := &Tree{cmd: cmd}
	if err := startTree(t, cmd); err != nil {
		return nil, err
	}
	return t, nil
}

// PID returns the process id of the command itself.
func (t *Tree) PID() int {
	if t.cmd == nil || t.cmd.Process == nil {
		return 0
	}
	return t.cmd.Process.Pid
}

// Kill ends the whole tree. It is idempotent: the second call reports the
// first call's outcome rather than trying again against a dead tree.
func (t *Tree) Kill() error {
	t.once.Do(func() { t.killErr = t.kill() })
	return t.killErr
}

// Release closes the tree handle. On Windows that closes the job object, which
// kills anything still running in it, so it is called after the process has
// been waited for rather than before.
func (t *Tree) Release() error {
	t.closed.Do(func() {
		if t.close != nil {
			t.closeErr = t.close()
		}
	})
	return t.closeErr
}

// Wait waits for the command itself to end and reports its exit code.
//
// An exit code of -1 means the process was ended by a signal or by the tree
// being killed, which is not the same as "exited with -1".
func (t *Tree) Wait() (int, error) {
	err := t.cmd.Wait()
	if t.cmd.ProcessState == nil {
		return -1, err
	}
	return t.cmd.ProcessState.ExitCode(), err
}

// ExitCodeOf reports the exit code a wait error carries, for callers that want
// to distinguish "the command failed" from "the command could not be run".
func ExitCodeOf(err error) (int, bool) {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), true
	}
	return 0, false
}
