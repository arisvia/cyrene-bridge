//go:build windows

package mcpserver

import (
	"fmt"
	"os/exec"
	"strings"
)

// processAlive reports whether a pid is still running.
//
// Windows has no signal-0 equivalent available without extra privileges, so
// tasklist is what answers.
func processAlive(pid int) bool {
	out, err := exec.Command("tasklist", "/fi", fmt.Sprintf("PID eq %d", pid), "/fo", "csv", "/nh").Output()
	if err != nil {
		return false
	}
	return !strings.Contains(string(out), "INFO: No tasks")
}
