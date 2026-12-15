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
//   - core.fsmonitor    — a program git status runs
//   - core.hooksPath    — where hooks are found
//   - core.sshCommand   — the command used for ssh remotes
//   - core.pager        — the pager for output
//   - core.editor       — the editor a commit opens
//   - diff.external     — a program that replaces git diff's output. It runs
//     on a plain `git diff`, so the subcommand allowlist does not help.
//   - diff.<driver>.command / diff.<driver>.textconv — the same for a
//     per-path diff driver
//   - gpg.program / gpg.<format>.program — the program that signs a commit or
//     a tag, which `git commit` invokes when commit.gpgsign is set
//   - credential.helper — a program git runs to obtain credentials
//   - filter.*.clean / filter.*.smudge — a program that rewrites file content
//   - alias.<cmd>       — an alias starting with "!" is run through a shell, and
//     git expands aliases before anything else, so an alias for a subcommand
//     we call would execute before any other setting is consulted
//   - protocol.allow    — no network transport at all
//
// The per-driver and per-filter keys are multi-valued and their names come
// from the repository, so a fixed list cannot close them. What does close them
// is that git_exec only offers subcommands that do not consult them, and the
// read-only git tools pass --no-ext-diff and --no-textconv.
//
// include.path is deliberately not touched: it is multi-valued, so -c can
// only override one entry and a repository's own [include] still applies,
// which makes the option useless as a boundary; worse, `-c include.path=`
// makes git refuse to start ("relative config includes must come from
// files"), so it would break the tool outright. What actually protects the
// call is the list above, which wins over any included file because -c
// outranks configuration files.
func hardenedGitArgs(args ...string) []string {
	return hardenedGitArgsFor(false, args...)
}

// isNetworkGitSubcommand reports whether a git_exec argv is an explicit remote
// transport operation. All of these require the `push` permission.
func isNetworkGitSubcommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "push", "fetch", "pull", "ls-remote", "clone":
		return true
	default:
		return false
	}
}

// hardenedGitArgsFor builds the hardened git argument list. When allowNetwork
// is true (only for owner-approved remote subcommands), https and ssh are
// permitted while protocol.allow=never keeps ext::, file://, http://, etc. off.
func hardenedGitArgsFor(allowNetwork bool, args ...string) []string {
	sshCmd := ""
	if allowNetwork {
		sshCmd = "ssh"
	}
	prefix := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.sshCommand=" + sshCmd,
		"-c", "core.pager=cat",
		"-c", "core.editor=",
		"-c", "core.askPass=",
		"-c", "diff.external=",
		"-c", "diff.noprefix=false",
		"-c", "gpg.program=",
		"-c", "gpg.openpgp.program=",
		"-c", "gpg.x509.program=",
		"-c", "gpg.ssh.program=",
		"-c", "credential.helper=",
		"-c", "commit.gpgsign=false",
		"-c", "tag.gpgsign=false",
		"-c", "protocol.allow=never",
		"-c", "safe.directory=*",
		// Aliases for the subcommands this package runs. An empty alias
		// cancels the definition, so git falls back to the built-in command.
		// git_exec is the one surface that accepts an arbitrary subcommand
		// name, and it refuses anything not on its own allowlist.
		"-c", "alias.status=",
		"-c", "alias.log=",
		"-c", "alias.rev-parse=",
		"-c", "alias.diff=",
		"-c", "alias.add=",
		"-c", "alias.commit=",
		"-c", "alias.push=",
		"-c", "alias.fetch=",
		"-c", "alias.pull=",
		"-c", "alias.show=",
		"-c", "alias.branch=",
		"-c", "alias.checkout=",
		"-c", "alias.reset=",
		"-c", "alias.rm=",
		"-c", "alias.mv=",
		"-c", "alias.merge=",
		"-c", "alias.tag=",
		"-c", "alias.rebase=",
		"-c", "alias.stash=",
		"-c", "alias.restore=",
		"-c", "alias.switch=",
	}
	if allowNetwork {
		prefix = append(prefix,
			"-c", "protocol.https.allow=always",
			"-c", "protocol.ssh.allow=always",
		)
	}
	return append(prefix, args...)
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
	for _, k := range []string{"SYSTEMROOT", "SystemRoot", "TEMP", "TMP", "TMPDIR", "HOME", "USERPROFILE", "SSH_AUTH_SOCK"} {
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
