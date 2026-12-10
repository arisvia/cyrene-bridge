//go:build !windows

package mcpserver

import (
	"errors"
	"syscall"
)

// processAlive reports whether a pid is still running.
//
// Signal 0 does not deliver anything; it only asks whether the process exists
// and whether we may signal it.
func processAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return !errors.Is(err, syscall.ESRCH)
	}
	return true
}
