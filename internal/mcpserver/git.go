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
// configuration from the repository it is pointed at. Reading a repository
// must never mean running code from it, so every setting that can name a
// program is pinned off here. The list has to be complete: git offers no
// switch to ignore a repository's local config, so each vector is closed
// individually.
//
// Closed here:
//   - core.fsmonitor   — a program git status runs
//   - core.hooksPath   — where hooks are found
//   - core.sshCommand  — the command used for ssh remotes
//   - core.pager       — the pager for output
//   - alias.<cmd>      — an alias starting with "!" is run through a shell, and
//     git expands aliases before anything else, so an alias for a subcommand
//     we call would execute before any other setting is consulted
//   - protocol.allow   — no network transport at all
//
// include.path is deliberately not touched: it is multi-valued, so -c can
// only override one entry and a repository's own [include] still applies,
// which makes the option useless as a boundary; worse, `-c include.path=`
// makes git refuse to start ("relative config includes must come from
// files"), so it would break the tool outright. What actually protects the
// call is the list above, which wins over any included file because -c
// outranks configuration files.
func hardenedGitArgs(args ...string) []string {
	return append([]string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.sshCommand=",
		"-c", "core.pager=cat",
		"-c", "core.editor=",
		"-c", "protocol.allow=never",
		"-c", "safe.directory=*",
		// Aliases for the subcommands this package runs. An empty alias
		// cancels the definition, so git falls back to the built-in command.
		"-c", "alias.status=",
		"-c", "alias.log=",
		"-c", "alias.rev-parse=",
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
