// Package cmdrisk classifies a command string before it runs.
//
// It is a classifier, not a sandbox. Nothing here decides whether a command
// may run — that is the permission key and the owner's card. What it decides
// is what the owner is shown and which decisions the card may offer, so a
// command whose effects cannot be described from its text is never presented
// as a routine one.
package cmdrisk

import (
	"fmt"
	"strings"
)

// Level is how dangerous a command looks.
type Level string

const (
	// LevelSafe is a command with a recognised, narrow effect.
	LevelSafe Level = "safe"
	// LevelCompound is a command that chains, redirects or substitutes, so
	// its real effect is not visible in the text the owner reads.
	LevelCompound Level = "compound"
	// LevelHigh is a command that matches a pattern known to destroy data,
	// escalate privilege or reach the network.
	LevelHigh Level = "high"
	// LevelUnknown is a command whose first word is not recognised. It is
	// treated like a compound command: the owner sees it and decides, but the
	// card offers no shortcut that would apply to anything else.
	LevelUnknown Level = "unknown"
)

// Analysis is what the classifier concluded about a command.
type Analysis struct {
	Level Level `json:"level"`
	// Prefix is the single normalised command word, for a safe command only.
	// It is what "allow similar" would be recorded as, and it is empty for
	// every other level so a compound command can never produce one.
	Prefix string `json:"prefix,omitempty"`
	// Reason says, in one sentence, why this level was chosen. It is shown on
	// the card so the owner is not asked to trust a label.
	Reason string `json:"reason"`
	// Flags are the specific patterns that were matched.
	Flags []string `json:"flags,omitempty"`
}

// compoundMarkers are the characters and sequences that make a command's real
// effect differ from its text: chaining, redirection, and substitution.
//
// A shell reads these before it runs anything, so a command containing one
// cannot be described by its first word. `%` is included because on Windows a
// variable is expanded before the command runs, so `del %USERPROFILE%` names
// no file the owner can read.
var compoundMarkers = []string{"&&", "||", ";", "|", ">", "<", "`", "$(", "%", "\n", "\r", "&"}

// highPatterns are substrings whose presence marks a command as high risk.
//
// The list is deliberately broad: a false positive costs the owner one extra
// look at a card, while a false negative lets a destructive command look
// routine. Matching is done on a normalised string with runs of whitespace
// collapsed and a space at each end, so `rm    -rf` and `rm -rf` are the same
// thing and a pattern written with a trailing space still matches at the end
// of the command.
//
// The normalisation also removes what a shell removes before it runs — cmd's
// `^` escape and quotes inside a word — so `r^m -rf` and `r""m -rf` are read as
// `rm -rf`. A classifier that read the raw text and a shell that read it
// differently would disagree about what the command is.
var highPatterns = []struct {
	needle string
	why    string
}{
	// Recursive deletion, however the flags are ordered or spelled.
	{"rm -rf", "deletes a directory tree without confirmation"},
	{"rm -fr", "deletes a directory tree without confirmation"},
	{"rm -r -f", "deletes a directory tree without confirmation"},
	{"rm -f -r", "deletes a directory tree without confirmation"},
	{"rm --recursive", "deletes a directory tree"},
	{"rm --force", "deletes without confirmation"},
	{"remove-item", "deletes files through PowerShell"},
	{"rd /s", "removes a directory tree"},
	{"rmdir /s", "removes a directory tree"},
	{"del /s", "deletes files in subdirectories"},
	{"del /q", "deletes without prompting"},
	{"del /f", "deletes read-only files"},
	// The flag may follow the path, so the /s form is matched anywhere.
	{" /s ", "deletes in subdirectories"},
	{" /s/q", "deletes in subdirectories"},
	// Writing to a device, whichever way it is spelled.
	{" dd ", "writes directly to a device"},
	{"dd if=", "writes directly to a device"},
	{"dd of=", "writes directly to a device"},
	{"mkfs", "formats a filesystem"},
	{"format ", "formats a filesystem"},
	{"format.com", "formats a filesystem"},
	{"diskpart", "edits disk partitions"},
	{"fsutil", "changes filesystem metadata"},
	{"cipher /w", "wipes free space"},
	// Privilege.
	{"sudo ", "runs with elevated privileges"},
	{"doas ", "runs with elevated privileges"},
	{"runas ", "runs as another user"},
	{"takeown", "takes ownership of files"},
	{"icacls", "changes file permissions"},
	{"chmod 777", "makes files world-writable"},
	{"chown -r", "changes file ownership"},
	// The machine itself.
	{"shutdown", "shuts the machine down"},
	{"reboot", "reboots the machine"},
	{"halt", "halts the machine"},
	{"bcdedit", "edits boot configuration"},
	{"vssadmin", "manages shadow copies"},
	// Accounts and the registry.
	{"net user", "changes user accounts"},
	{"net use", "mounts a network share"},
	{"reg delete", "deletes registry keys"},
	{"reg add", "adds a registry key"},
	{"schtasks", "schedules a task"},
	{"set-executionpolicy", "changes the script policy"},
	// Running a string as a command, in either shell's spelling.
	{"invoke-expression", "runs a string as a command"},
	{"iex ", "runs a string as a command"},
	{"iex(", "runs a string as a command"},
	{"-enc ", "runs an encoded command"},
	{"-encodedcommand", "runs an encoded command"},
	{"-e ", "runs an encoded command"},
	{"eval ", "runs a string as a command"},
	// The network, and anything that fetches or installs.
	{"curl", "reaches the network"},
	{"wget", "reaches the network"},
	{"invoke-webrequest", "reaches the network"},
	{"irm ", "reaches the network"},
	{"certutil", "downloads a file"},
	{"bitsadmin", "downloads a file"},
	{"ssh ", "opens a remote session"},
	{"scp ", "copies to or from a remote host"},
	{"rsync ", "copies to or from a remote host"},
	{"mount ", "mounts a filesystem"},
	{"npm publish", "publishes a package"},
	{"go install", "installs a binary"},
	{"pip install", "installs a package"},
	{"npm install -g", "installs a package globally"},
	{"winget install", "installs software"},
	{"choco install", "installs software"},
	{"docker run", "starts a container"},
	// Discarding work that cannot be recovered from the working tree.
	{"git push --force", "overwrites remote history"},
	{"git push -f", "overwrites remote history"},
	{"git reset --hard", "discards uncommitted work"},
	{"git clean -f", "deletes untracked files"},
	{"git checkout --", "discards uncommitted work"},
	{"git branch -d", "deletes a branch"},
	{"git stash drop", "discards stashed work"},
	// Covering tracks.
	{"wevtutil cl", "clears a log"},
	{"clear-history", "clears shell history"},
	{"history -c", "clears shell history"},
}

// safeSubcommands maps a command word to the second words that make it safe.
//
// A whole first word is not enough to describe what a command does. `python`,
// `node`, `make` and `find` all run code of the caller's choosing, `cat` and
// `type` read any file on the machine, and `git` reaches a remote — so
// remembering the word `python` would let the next `python -c "..."` through
// with no card at all, which is a standing permission to run anything. What
// makes `go test ./...` describable is `go test`, not `go`.
//
// A word with an empty list is safe on its own, because it takes no argument
// that changes what it does. A word that is absent from this map is not safe.
//
// The list says nothing about whether a command may run; it says that its
// effect is narrow enough to describe by its first two words.
var safeSubcommands = map[string][]string{
	// Build and test. The subcommand is what bounds the effect: `go run`
	// executes a program, `go test` does not.
	"go":     {"test", "build", "vet", "fmt", "list", "version", "mod", "env", "doc", "tool"},
	"npm":    {"test", "run", "ls", "ci", "audit", "outdated", "why", "pack"},
	"pnpm":   {"test", "run", "list", "ls", "why", "audit", "outdated"},
	"yarn":   {"test", "run", "list", "why", "audit", "outdated"},
	"bun":    {"test", "run", "build", "pm"},
	"cargo":  {"test", "build", "check", "fmt", "clippy", "tree", "metadata", "doc"},
	"mvn":    {"test", "verify", "compile", "validate", "dependency"},
	"gradle": {"test", "build", "check", "tasks", "dependencies", "projects"},
	"dotnet": {"test", "build", "restore", "list", "format"},
	"cmake":  {"--build", "--version"},
	// Linters and formatters check code rather than run it.
	"tsc": {}, "eslint": {}, "prettier": {}, "gofmt": {}, "gofumpt": {},
	"golangci-lint": {}, "staticcheck": {}, "shellcheck": {}, "ruff": {},
	"black": {}, "mypy": {}, "flake8": {}, "rustfmt": {},
	// Inspection that cannot reach outside the directory it is pointed at.
	"ls": {}, "dir": {}, "tree": {}, "wc": {}, "pwd": {}, "whoami": {},
	"date": {}, "uname": {}, "which": {}, "where": {}, "file": {}, "stat": {},
	"du": {}, "df": {}, "echo": {}, "head": {}, "tail": {}, "grep": {}, "rg": {},
	"fd": {},
	// Version control, read-only forms only. Anything that writes or reaches
	// a remote is absent, so `git push` is not safe however it is spelled.
	"git": {"status", "log", "diff", "show", "branch", "remote", "describe",
		"rev-parse", "ls-files", "blame", "tag", "config", "shortlog", "count-objects"},
	"hg":  {"status", "log", "diff", "summary", "branches", "identify"},
	"svn": {"status", "log", "diff", "info", "list"},
	// Compilers, which produce an artefact rather than running it.
	"gcc": {}, "clang": {}, "javac": {}, "rustc": {},
}

// neverSafe are words that can never be safe, whatever follows them.
//
// They are listed explicitly rather than left absent so that a caller reading
// the classification can see why a command was refused the shortcut: each of
// these runs code, reads any file, or reaches the network on the strength of
// an argument the classifier cannot bound.
var neverSafe = map[string]string{
	"python":     "runs code given as an argument",
	"python3":    "runs code given as an argument",
	"py":         "runs code given as an argument",
	"node":       "runs code given as an argument",
	"deno":       "runs code given as an argument",
	"bunx":       "runs code given as an argument",
	"npx":        "runs code given as an argument",
	"java":       "runs code given as an argument",
	"perl":       "runs code given as an argument",
	"ruby":       "runs code given as an argument",
	"php":        "runs code given as an argument",
	"pwsh":       "runs code given as an argument",
	"powershell": "runs code given as an argument",
	"cmd":        "runs another command line",
	"sh":         "runs another command line",
	"bash":       "runs another command line",
	"zsh":        "runs another command line",
	"eval":       "runs a string as a command",
	"make":       "runs whatever its makefile defines",
	"cat":        "reads any file on this machine",
	"type":       "reads any file on this machine",
	"more":       "reads any file on this machine",
	"less":       "reads any file on this machine",
	"find":       "can execute a program for every file it finds",
	"xargs":      "runs a program on its input",
	"curl":       "reaches the network",
	"wget":       "reaches the network",
	"ssh":        "opens a remote session",
	"scp":        "copies to or from a remote host",
	"rsync":      "copies to or from a remote host",
	"docker":     "starts a container",
	"kubectl":    "changes a cluster",
}

// Analyse classifies a command string.
func Analyse(command string) Analysis {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return Analysis{Level: LevelUnknown, Reason: "the command is empty"}
	}

	// A NUL cannot be passed to a process at all, and its presence means the
	// string was not written by something expecting it to run.
	if strings.ContainsRune(trimmed, 0) {
		return Analysis{
			Level:  LevelHigh,
			Reason: "the command contains a NUL byte, which no process can receive",
			Flags:  []string{"nul byte"},
		}
	}

	normalised := normalise(trimmed)

	var flags []string
	for _, m := range compoundMarkers {
		if strings.Contains(trimmed, m) {
			flags = append(flags, "uses "+describeMarker(m))
		}
	}

	// High-risk patterns are checked on the normalised text and win over
	// everything else: a command that is both chained and destructive is
	// reported as destructive.
	var highFlags []string
	for _, p := range highPatterns {
		if strings.Contains(normalised, p.needle) {
			highFlags = append(highFlags, p.why)
		}
	}
	if len(highFlags) > 0 {
		return Analysis{
			Level:  LevelHigh,
			Reason: "this command " + joinReasons(highFlags),
			Flags:  append(flags, highFlags...),
		}
	}

	if len(flags) > 0 {
		return Analysis{
			Level:  LevelCompound,
			Reason: "the command " + joinReasons(flags) + ", so what it runs is not fully shown here",
			Flags:  flags,
		}
	}

	// The path check reads the word as written, before any path or extension
	// is stripped: `.\go.exe` and `go` are the same command name once the path
	// is removed, and only the spelling tells them apart.
	raw := leadingWord(trimmed)
	word := strings.ToLower(firstWord(trimmed))

	// A word that can never be safe is reported as such, so the card says why
	// rather than calling the command merely unfamiliar.
	if why, bad := neverSafe[word]; bad {
		return Analysis{
			Level:  LevelUnknown,
			Reason: "this command " + why + ", so what it does is not described by its first word",
		}
	}
	// A path spells out which program runs, which is the caller's choice of
	// code rather than a command on PATH. `.\go.exe` is not the `go` the
	// classifier knows, and a directory a cloned repository controls is where
	// such a file would be planted.
	if IsPathLike(raw) {
		return Analysis{
			Level:  LevelUnknown,
			Reason: "this command runs a program by path, so what it does depends on that file",
		}
	}

	subs, known := safeSubcommands[word]
	if !known {
		return Analysis{
			Level:  LevelUnknown,
			Reason: "the command starts with " + quoteWord(firstWord(trimmed)) + ", which this build does not recognise",
		}
	}
	if len(subs) == 0 {
		return Analysis{
			Level:  LevelSafe,
			Prefix: word,
			Reason: "runs " + word + ", which does not take an argument that changes what it does",
		}
	}
	// The second word has to be one of the bounded ones. An option is not a
	// subcommand: `go -C /elsewhere test` is not `go test`.
	second := secondWord(trimmed)
	if second == "" || strings.HasPrefix(second, "-") {
		return Analysis{
			Level:  LevelUnknown,
			Reason: fmt.Sprintf("%s needs a subcommand this build recognises before it can describe what it does", word),
		}
	}
	for _, s := range subs {
		if strings.EqualFold(s, second) {
			return Analysis{
				Level:  LevelSafe,
				Prefix: word + " " + strings.ToLower(second),
				Reason: "runs " + word + " " + strings.ToLower(second) + ", whose effect does not depend on its arguments",
			}
		}
	}
	return Analysis{
		Level:  LevelUnknown,
		Reason: fmt.Sprintf("%s %s is not one of the %s forms this build can describe", word, quoteWord(second), word),
	}
}

// normalise reduces a command to what the shell will actually run, for
// pattern matching.
//
// Three things are removed, because a shell removes them before it runs
// anything: cmd.exe's `^` escape, quotes inside a word, and runs of
// whitespace. `r^m -rf` and `r""m -rf` are both `rm -rf` to the shell, and a
// classifier that read the raw text would disagree with it about what the
// command is.
//
// The result is padded with one space at each end, so a pattern written with a
// leading or trailing space matches at the edge of the command: `" dd "`
// matches `dd of=/dev/sda` as well as `echo dd`. Trimming instead would leave
// every such pattern unable to match a first or last word.
func normalise(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte(' ')
	space := true
	for _, r := range strings.ToLower(s) {
		switch r {
		case '^', '"', '\'':
			// Removed by the shell, so it must not hide a pattern.
			continue
		case ' ', '\t', '\n', '\r', '\v', '\f':
			if !space {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		space = false
		b.WriteRune(r)
	}
	if !space {
		b.WriteByte(' ')
	}
	return b.String()
}

// firstWord returns the command word, with any path and extension stripped.
//
// `C:\Program Files\nodejs\node.exe` and `node` are the same command for this
// purpose: the owner should not be shown a different risk level because the
// caller spelled the interpreter's path out.
//
// The word is read the way a shell reads it, so a quoted path containing
// spaces stays one word. Splitting on whitespace alone would read
// `"C:\Program Files\nodejs\node.exe"` as `C:\Program`, which is not a command
// and would make an ordinary `node` invocation look unrecognised.
func firstWord(s string) string {
	word := leadingWord(s)
	if word == "" {
		return ""
	}
	// Both separators are checked because a Windows command can be spelled
	// with either, and filepath.Base only honours the host's own.
	if i := strings.LastIndexAny(word, `/\`); i >= 0 {
		word = word[i+1:]
	}
	// The extension is stripped case-insensitively: GO.EXE and go.exe are the
	// same program, and folding only here would make the lookup below miss a
	// spelling the shell accepts.
	for _, ext := range []string{".exe", ".cmd", ".bat", ".com"} {
		if len(word) > len(ext) && strings.EqualFold(word[len(word)-len(ext):], ext) {
			word = word[:len(word)-len(ext)]
			break
		}
	}
	return word
}

// secondWord reads the word after the first, honouring quotes the same way.
// It is what bounds a command whose first word alone does not describe it.
func secondWord(s string) string {
	rest := strings.TrimLeft(s, " \t\r\n\v\f")
	first := leadingWord(rest)
	if first == "" {
		return ""
	}
	// Advance past the first word, including its quotes, so a path with a
	// space does not turn its tail into the second word.
	if q := rest[0]; q == '"' || q == '\'' {
		if end := strings.IndexByte(rest[1:], q); end >= 0 {
			rest = rest[1+end+1:]
		} else {
			return ""
		}
	} else {
		rest = rest[len(first):]
	}
	return leadingWord(rest)
}

// leadingWord reads the first word of a command string, honouring quotes.
//
// A quote that is never closed consumes the rest of the string, which is what
// a shell does too, so an unbalanced quote cannot make the classifier see a
// shorter command than the shell will run.
func leadingWord(s string) string {
	s = strings.TrimLeft(s, " \t\r\n\v\f")
	if s == "" {
		return ""
	}
	q := s[0]
	if q == '"' || q == '\'' {
		if end := strings.IndexByte(s[1:], q); end >= 0 {
			return s[1 : 1+end]
		}
		return s[1:]
	}
	if i := strings.IndexAny(s, " \t\r\n\v\f"); i >= 0 {
		return s[:i]
	}
	return s
}

func quoteWord(w string) string {
	if w == "" {
		return "nothing"
	}
	if len(w) > 40 {
		w = w[:40] + "…"
	}
	return `"` + w + `"`
}

func describeMarker(m string) string {
	switch m {
	case "&&":
		return "a chain that only continues on success"
	case "||":
		return "a chain that continues on failure"
	case ";":
		return "a separator that runs a second command"
	case "|":
		return "a pipe, so its output feeds another program"
	case ">":
		return "a redirection that writes to a file"
	case "<":
		return "a redirection that reads from a file"
	case "`":
		return "a substitution that runs an embedded command"
	case "$(":
		return "a substitution that runs an embedded command"
	case "%":
		return "a variable that is expanded before the command runs"
	case "&":
		return "a separator that runs a second command"
	case "\n", "\r":
		return "a line break, so more than one command is present"
	}
	return "a shell construct"
}

func joinReasons(reasons []string) string {
	// Three is enough for a card; a longer list is noise.
	if len(reasons) > 3 {
		reasons = reasons[:3]
	}
	switch len(reasons) {
	case 0:
		return ""
	case 1:
		return reasons[0]
	case 2:
		return reasons[0] + " and " + reasons[1]
	}
	return strings.Join(reasons[:len(reasons)-1], ", ") + " and " + reasons[len(reasons)-1]
}

// AllowsSimilar reports whether "allow similar" may be offered for this
// command.
//
// It is offered for a safe command only. A compound, high-risk or unrecognised
// command has no single prefix that describes what it does, so remembering one
// would let the next command through on the strength of a word it shares.
func (a Analysis) AllowsSimilar() bool {
	return a.Level == LevelSafe && a.Prefix != ""
}

// MatchesPrefix reports whether a command is covered by a prefix the owner
// allowed.
//
// The comparison is on the whole prefix, which is one word or two — never a
// substring, so `go test` must not cover `go testrace`, and `go` must not
// cover `gopher`. A compound command is never covered, because its first words
// describe only part of what it runs. A command the classifier does not call
// safe is never covered either: a prefix that was allowed while the command
// read as ordinary must not silently carry a form of it that does not.
func MatchesPrefix(command string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return false
	}
	for _, m := range compoundMarkers {
		if strings.Contains(trimmed, m) {
			return false
		}
	}
	// The command is classified again rather than compared word by word, so
	// the same rules that decide whether a card may offer the shortcut decide
	// whether a recorded one applies.
	a := Analyse(command)
	if a.Level != LevelSafe {
		return false
	}
	for _, p := range prefixes {
		if strings.EqualFold(p, a.Prefix) {
			return true
		}
	}
	return false
}

// IsPathLike reports whether a word names a file in a particular place rather
// than a command to be looked up on PATH.
//
// What makes a path dangerous is the directory it names: `.\go.exe` is
// whatever sits in the working directory, which is a directory the model
// chooses and a cloned repository controls. A bare `go.exe` is resolved on
// PATH exactly as `go` is, so the extension alone does not make it a path —
// treating it as one would refuse `go.exe test ./...` on a machine where that
// is how the toolchain is spelled.
func IsPathLike(word string) bool {
	if word == "" {
		return false
	}
	// A separator or a drive letter means a particular file, not a lookup.
	return strings.ContainsAny(word, `/\`) || (len(word) > 1 && word[1] == ':')
}

// IsGitPush reports whether a command invokes `git push` (including forms with
// global git flags before `push`, such as `git -C repo push`).
func IsGitPush(command string) bool {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return false
	}
	if !strings.EqualFold(firstWord(trimmed), "git") {
		return false
	}
	tokens, ok := splitTokens(trimmed)
	if !ok || len(tokens) < 2 {
		return false
	}
	for _, tok := range tokens[1:] {
		if strings.EqualFold(tok, "push") {
			return true
		}
	}
	return false
}

// IsSafeAgentBranchPush reports whether a command is a strictly bounded
// `git push` to an `agent/*` branch (Scheme A unattended workflow).
//
// It refuses compound shell markers, force/delete/tag/mirror/all flags, URL
// remotes, and any target ref that does not resolve to `agent/<name>`.
func IsSafeAgentBranchPush(command string) bool {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return false
	}
	for _, m := range compoundMarkers {
		if strings.Contains(trimmed, m) {
			return false
		}
	}
	if IsPathLike(leadingWord(trimmed)) || !strings.EqualFold(firstWord(trimmed), "git") {
		return false
	}
	tokens, ok := splitTokens(trimmed)
	if !ok || len(tokens) < 4 || !strings.EqualFold(tokens[1], "push") {
		return false
	}
	var pos []string
	for _, tok := range tokens[2:] {
		if strings.HasPrefix(tok, "-") {
			// Only allow upstream-tracking flags; reject force, delete, tags, etc.
			if tok == "-u" || tok == "--set-upstream" {
				continue
			}
			return false
		}
		pos = append(pos, tok)
	}
	if len(pos) != 2 {
		return false
	}
	remote, refspec := pos[0], pos[1]
	if !isSafeRemoteName(remote) {
		return false
	}
	if strings.HasPrefix(refspec, "+") || strings.HasPrefix(refspec, ":") {
		return false
	}
	dst := refspec
	if i := strings.IndexByte(refspec, ':'); i >= 0 {
		src := refspec[:i]
		dst = refspec[i+1:]
		if src == "" || dst == "" || strings.HasPrefix(src, "+") || !isValidRefPart(src) {
			return false
		}
	}
	dst = strings.TrimPrefix(dst, "refs/heads/")
	if !strings.HasPrefix(dst, "agent/") || len(dst) <= len("agent/") {
		return false
	}
	return isValidRefPart(dst)
}

func isSafeRemoteName(s string) bool {
	if s == "" || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func isValidRefPart(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") ||
		strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") ||
		strings.Contains(s, "..") || strings.Contains(s, "//") || strings.Contains(s, "@{") {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == '/' {
			continue
		}
		return false
	}
	return true
}

func splitTokens(s string) ([]string, bool) {
	var out []string
	var cur strings.Builder
	inTok := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
			inTok = true
		case ' ', '\t', '\r', '\n', '\v', '\f':
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteByte(c)
			inTok = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out, true
}
