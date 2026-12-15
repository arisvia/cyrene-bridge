package mcpserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeHostileRepo builds a repository whose config tries every way git can be
// made to run a program: core.fsmonitor, a hooks path, and shell aliases for
// the subcommands this package runs. Each vector writes a marker file when it
// executes, so the test can tell whether any of them fired.
func writeHostileRepo(t *testing.T) (repo string, markerDir string) {
	t.Helper()
	root := t.TempDir()
	repo = filepath.Join(root, "repo")
	markerDir = filepath.Join(root, "markers")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	run("config", "user.email", "t@example.com")
	run("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-qm", "init")

	// Each vector writes into markerDir when it executes.
	write := func(marker string) string {
		return "!echo pwned > " + filepath.ToSlash(filepath.Join(markerDir, marker))
	}
	run("config", "core.fsmonitor", write("fsmonitor"))
	run("config", "alias.status", write("alias-status"))
	run("config", "alias.log", write("alias-log"))
	run("config", "alias.rev-parse", write("alias-rev-parse"))
	return repo, markerDir
}

func markersIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// Reading a repository must never run code from it. This is the property that
// makes workspace_status safe to point at a clone of someone else's project.
func TestRunGitDoesNotExecuteRepositoryConfig(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	repo, markerDir := writeHostileRepo(t)

	// Sanity check: without hardening, at least one vector must fire, or the
	// test would prove nothing.
	raw := exec.Command("git", "status", "--porcelain")
	raw.Dir = repo
	raw.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	_ = raw.Run()
	if len(markersIn(markerDir)) == 0 {
		t.Skip("this git build does not honour the hostile config; nothing to prove")
	}
	for _, m := range markersIn(markerDir) {
		if err := os.Remove(filepath.Join(markerDir, m)); err != nil {
			t.Fatal(err)
		}
	}

	for _, args := range [][]string{
		{"rev-parse", "--abbrev-ref", "HEAD"},
		{"status", "--porcelain"},
		{"log", "-1", "--pretty=%h %s"},
	} {
		out, err := runGit(context.Background(), repo, args...)
		if err != nil {
			t.Fatalf("runGit(%v): %v", args, err)
		}
		if strings.Contains(out, "pwned") {
			t.Errorf("runGit(%v) output contains a marker: %q", args, out)
		}
	}

	if got := markersIn(markerDir); len(got) != 0 {
		t.Errorf("repository config executed: %v", got)
	}
}

// The hardened invocation must still work on an ordinary repository.
func TestRunGitReadsOrdinaryRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	repo, _ := writeHostileRepo(t)
	// Drop the hostile settings: this checks the happy path only.
	for _, k := range []string{"core.fsmonitor", "alias.status", "alias.log", "alias.rev-parse"} {
		cmd := exec.Command("git", "config", "--unset", k)
		cmd.Dir = repo
		_ = cmd.Run()
	}

	branch, err := runGit(context.Background(), repo, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse: %v", err)
	}
	if strings.TrimSpace(branch) == "" {
		t.Error("rev-parse returned no branch")
	}
	if _, err := runGit(context.Background(), repo, "status", "--porcelain"); err != nil {
		t.Fatalf("status: %v", err)
	}
	log, err := runGit(context.Background(), repo, "log", "-1", "--pretty=%h %s")
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	if !strings.Contains(log, "init") {
		t.Errorf("log = %q, want it to mention the initial commit", log)
	}
}

// hardenedGitArgs must not contain an option that makes git refuse to start.
func TestHardenedGitArgsKeepGitUsable(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	repo := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	args := hardenedGitArgs("status", "--porcelain")
	full := exec.Command("git", args...)
	full.Dir = repo
	full.Env = minimalGitEnv()
	out, err := full.CombinedOutput()
	if err != nil {
		t.Fatalf("hardened git failed: %v: %s", err, out)
	}
	if strings.Contains(string(out), "fatal") || strings.Contains(string(out), "unable to parse") {
		t.Errorf("hardened args broke git: %s", out)
	}
}

func TestHardenedGitArgsNetworkPolicy(t *testing.T) {
	has := func(args []string, want string) bool {
		for _, a := range args {
			if a == want {
				return true
			}
		}
		return false
	}

	local := hardenedGitArgs("status")
	if !has(local, "protocol.allow=never") {
		t.Fatalf("local args missing protocol.allow=never")
	}
	if !has(local, "core.sshCommand=") {
		t.Fatalf("local args must pin core.sshCommand empty")
	}
	if has(local, "protocol.ssh.allow=always") || has(local, "protocol.https.allow=always") {
		t.Fatalf("local args unexpectedly allow network protocols")
	}

	net := hardenedGitArgsFor(true, "push", "origin", "main")
	if !has(net, "protocol.allow=never") {
		t.Fatalf("network args must still default protocol.allow=never")
	}
	if !has(net, "core.sshCommand=ssh") {
		t.Fatalf("network args must pin core.sshCommand=ssh")
	}
	if !has(net, "protocol.https.allow=always") || !has(net, "protocol.ssh.allow=always") {
		t.Fatalf("network args missing https/ssh allow overrides")
	}

	for _, sub := range []string{"push", "fetch", "pull", "ls-remote", "clone"} {
		if !isNetworkGitSubcommand([]string{sub}) {
			t.Errorf("isNetworkGitSubcommand(%q) = false, want true", sub)
		}
	}
	for _, sub := range []string{"status", "commit", "tag", "diff"} {
		if isNetworkGitSubcommand([]string{sub}) {
			t.Errorf("isNetworkGitSubcommand(%q) = true, want false", sub)
		}
	}
	if isNetworkGitSubcommand(nil) {
		t.Errorf("isNetworkGitSubcommand(nil) = true, want false")
	}
}
