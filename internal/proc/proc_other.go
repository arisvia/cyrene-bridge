//go:build !windows

package proc

import (
	"fmt"
	"os/exec"
	"syscall"
)

// startTree starts cmd in its own process group.
//
// Setpgid puts the command and everything it spawns into one group, and
// killing the negative group id reaches all of them. Without it, a command
// that spawns a child leaves that child behind when the direct process is
// killed — the same leftover the Windows job object exists to prevent.
func startTree(t *Tree, cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	t.kill = func() error {
		// The group id is the process id of the group leader. A process that
		// already ended makes the kill fail with ESRCH, which is not an error
		// worth reporting: the tree is gone, which is what was asked for.
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			return fmt.Errorf("the process tree could not be ended: %w", err)
		}
		return nil
	}
	// Match Windows job-object close semantics: releasing the handle
	// guarantees no leftover process tree outlives the handle.
	t.close = func() error { return t.Kill() }
	return nil
}
