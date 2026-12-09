package mcpserver

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// gitTimeout keeps the status tool well inside the 45 second foreground budget
// (Cloudflare's read timeout is 125 seconds).
const gitTimeout = 5 * time.Second

// runGit runs a read-only git command in dir and returns stdout. It is used
// only by describeWorkspace, never with caller-supplied arguments.
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	// Keep git from prompting or reading user config that could hang.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
