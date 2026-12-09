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

// hardenedGitArgs prefixes a git invocation with settings that stop the
// repository itself from choosing what runs.
//
// A workspace may be a clone of someone else's code, and git honours
// configuration from the repository it is pointed at: `core.fsmonitor` names a
// program that `git status` executes, `core.hooksPath` redirects hooks, and
// `[include]` pulls in further config. Reading a repository must therefore
// never mean running code from it, so the repository's own config is disabled
// for every call and the dangerous knobs are pinned off.
func hardenedGitArgs(args ...string) []string {
	return append([]string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.sshCommand=",
		"-c", "core.pager=cat",
		"-c", "protocol.allow=never",
		"-c", "safe.directory=*",
		"-c", "include.path=",
	}, args...)
}

// minimalGitEnv is the complete environment handed to git. The bridge's own
// environment (which may hold CF_API_TOKEN, CYRENE_BRIDGE_DCR_TOKEN and the
// panel password) is deliberately not inherited, and both global and system
// git configuration are pointed at the null device so only the repository
// being inspected can influence the call.
func minimalGitEnv() []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_PAGER=cat",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"LC_ALL=C",
	}
	for _, k := range []string{"SYSTEMROOT", "SystemRoot", "TEMP", "TMP", "TMPDIR", "HOME", "USERPROFILE"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// runGit runs a read-only git command in dir and returns stdout. The arguments
// are always hard-coded by the caller; no caller-supplied value ever reaches
// this function.
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", hardenedGitArgs(args...)...)
	cmd.Dir = dir
	cmd.Env = minimalGitEnv()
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
