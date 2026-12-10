// Package cmdrisk classifies a command string before it runs.
//
// It is a classifier, not a sandbox. Nothing here decides whether a command
// may run — that is the permission key and the owner's card. What it decides
// is what the owner is shown and which decisions the card may offer, so a
// command whose effects cannot be described from its text is never presented
// as a routine one.
package cmdrisk

import (
	"path/filepath"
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
// collapsed, so `rm    -rf` and `rm -rf` are the same thing.
var highPatterns = []struct {
	needle string
	why    string
}{
	{"rm -rf", "deletes a directory tree without confirmation"},
	{"rm -fr", "deletes a directory tree without confirmation"},
	{"sudo ", "runs with elevated privileges"},
	{"doas ", "runs with elevated privileges"},
	{"runas ", "runs as another user"},
	{"mkfs", "formats a filesystem"},
	{"format ", "formats a filesystem"},
	{" dd ", "writes directly to a device"},
	{"dd if=", "writes directly to a device"},
	{"shutdown", "shuts the machine down"},
	{"reboot", "reboots the machine"},
	{"halt", "halts the machine"},
	{"remove-item", "deletes files through PowerShell"},
	{"del /s", "deletes files in subdirectories"},
	{"del /q", "deletes without prompting"},
	{"rd /s", "removes a directory tree"},
	{"rmdir /s", "removes a directory tree"},
	{"reg delete", "deletes registry keys"},
	{"net user", "changes user accounts"},
	{"diskpart", "edits disk partitions"},
	{"bcdedit", "edits boot configuration"},
	{"vssadmin", "manages shadow copies"},
	{"takeown", "takes ownership of files"},
	{"icacls", "changes file permissions"},
	{"chmod 777", "makes files world-writable"},
	{"chown -r", "changes file ownership"},
	{"git push --force", "overwrites remote history"},
	{"git push -f", "overwrites remote history"},
	{"git reset --hard", "discards uncommitted work"},
	{"git clean -fd", "deletes untracked files"},
	{"git checkout --", "discards uncommitted work"},
	{"git branch -d", "deletes a branch"},
	{"git stash drop", "discards stashed work"},
	{"curl", "reaches the network"},
	{"wget", "reaches the network"},
	{"invoke-webrequest", "reaches the network"},
	{"invoke-expression", "runs a string as a command"},
	{"iex ", "runs a string as a command"},
	{"powershell -enc", "runs an encoded command"},
	{"powershell -e ", "runs an encoded command"},
	{"certutil -urlcache", "downloads a file"},
	{"bitsadmin", "downloads a file"},
	{"schtasks", "schedules a task"},
	{"reg add", "adds a registry key"},
	{"set-executionpolicy", "changes the script policy"},
	{"npm publish", "publishes a package"},
	{"go install", "installs a binary"},
	{"pip install", "installs a package"},
	{"npm install -g", "installs a package globally"},
	{"winget install", "installs software"},
	{"choco install", "installs software"},
	{"docker run", "starts a container"},
	{"ssh ", "opens a remote session"},
	{"scp ", "copies to or from a remote host"},
	{"net use", "mounts a network share"},
	{"mount ", "mounts a filesystem"},
	{"fsutil", "changes filesystem metadata"},
	{"cipher /w", "wipes free space"},
	{"wevtutil cl", "clears a log"},
	{"clear-history", "clears shell history"},
	{"history -c", "clears shell history"},
}

// safeCommands are the first words that are recognised as ordinary build,
// test and inspection commands. Only a command whose first word is in this
// list, and which carries no compound marker, is treated as safe.
//
// The list says nothing about whether the command is allowed to run; it says
// that its effect is narrow enough to describe by its first word.
var safeCommands = map[string]bool{
	// Build and test.
	"go": true, "npm": true, "pnpm": true, "yarn": true, "bun": true,
	"node": true, "deno": true, "python": true, "python3": true, "py": true,
	"pytest": true, "cargo": true, "rustc": true, "mvn": true, "gradle": true,
	"dotnet": true, "make": true, "cmake": true, "tsc": true, "vite": true,
	"eslint": true, "prettier": true, "jest": true, "vitest": true, "mocha": true,
	// Inspection.
	"ls": true, "dir": true, "cat": true, "type": true, "head": true, "tail": true,
	"wc": true, "grep": true, "find": true, "fd": true, "rg": true, "tree": true,
	"echo": true, "pwd": true, "whoami": true, "date": true, "uname": true,
	"which": true, "where": true, "file": true, "stat": true, "du": true, "df": true,
	// Version control, read-only by default; the dangerous forms are caught by
	// highPatterns above.
	"git": true, "hg": true, "svn": true,
	// Compilers and linters.
	"gcc": true, "clang": true, "javac": true, "java": true, "gofmt": true,
	"gofumpt": true, "golangci-lint": true, "staticcheck": true, "vet": true,
	"shellcheck": true, "ruff": true, "black": true, "mypy": true, "flake8": true,
	"rustfmt": true, "clippy-driver": true,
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

	prefix := firstWord(trimmed)
	if safeCommands[strings.ToLower(prefix)] {
		return Analysis{
			Level:  LevelSafe,
			Prefix: strings.ToLower(prefix),
			Reason: "runs " + prefix + ", an ordinary build, test or inspection command",
		}
	}
	return Analysis{
		Level:  LevelUnknown,
		Reason: "the command starts with " + quoteWord(prefix) + ", which this build does not recognise",
	}
}

// normalise lower-cases the command and collapses every run of whitespace to
// one space, so a pattern is not evaded by padding.
func normalise(s string) string {
	lower := strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(lower))
	space := false
	for _, r := range lower {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f' {
			if !space {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		space = false
		b.WriteRune(r)
	}
	// A leading and trailing space would break a prefix match such as " dd ".
	out := b.String()
	return strings.TrimSpace(out)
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
	word = strings.TrimSuffix(word, ".exe")
	word = strings.TrimSuffix(word, ".cmd")
	word = strings.TrimSuffix(word, ".bat")
	return word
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
// The comparison is on the first word alone. A prefix is never a substring
// match: `go` must not allow `gopher`, and a compound command must not be
// allowed by any prefix, because its first word describes only part of what
// it runs.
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
	// A prefix that was allowed while this command was classified high risk
	// must not silently cover a high-risk form of it: `git` is a safe prefix,
	// `git push --force` is not.
	if a := Analyse(command); a.Level == LevelHigh {
		return false
	}
	word := strings.ToLower(firstWord(trimmed))
	for _, p := range prefixes {
		if strings.EqualFold(p, word) {
			return true
		}
	}
	return false
}

// SafePrefixes returns the first words this build recognises, for the panel's
// display. The order is stable so the list does not shuffle between calls.
func SafePrefixes() []string {
	out := make([]string, 0, len(safeCommands))
	for k := range safeCommands {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// IsPathLike reports whether a word names a file rather than a command on
// PATH. A path-like first word means the command's behaviour depends on a file
// inside the workspace, which the owner should see spelled out.
func IsPathLike(word string) bool {
	if word == "" {
		return false
	}
	if strings.ContainsAny(word, `/\`) {
		return true
	}
	if len(word) > 1 && word[1] == ':' {
		return true
	}
	return filepath.Ext(word) != ""
}
