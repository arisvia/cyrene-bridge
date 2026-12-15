package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
)

// RuntimeEnv holds startup-only runtime environment variables loaded from
// <data-dir>/.env. It is deliberately separate from the panel's secret env
// store: values here are never shown in the UI and never fed to output
// redaction, while PATH_PREPEND / PATH_APPEND (or PATH) safely extend the
// process PATH without wiping system directories.
type RuntimeEnv struct {
	PathPrepend []string
	PathAppend  []string
	Vars        map[string]string
	SourceFile  string
}

// LoadRuntimeEnv reads a .env file at path. A missing file is not an error and
// returns an empty RuntimeEnv with SourceFile == "".
func LoadRuntimeEnv(path string) (*RuntimeEnv, error) {
	rt := &RuntimeEnv{Vars: make(map[string]string)}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return rt, nil
		}
		return nil, err
	}
	defer f.Close()

	rt.SourceFile = path
	scanner := bufio.NewScanner(f)
	// Allow long PATH lines (up to 1 MiB).
	scanner.Buffer(make([]byte, 4096), 1<<20)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if lineNo == 1 {
			line = strings.TrimPrefix(line, "\uFEFF")
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("%s:%d: expected KEY=VALUE", path, lineNo)
		}
		key := strings.TrimSpace(line[:eq])
		if !validDotEnvKey(key) {
			return nil, fmt.Errorf("%s:%d: invalid variable name %q", path, lineNo, key)
		}
		val := parseDotEnvValue(line[eq+1:])

		switch strings.ToUpper(key) {
		case "PATH_PREPEND":
			rt.PathPrepend = append(rt.PathPrepend, splitPathEntries(val)...)
		case "PATH_APPEND":
			rt.PathAppend = append(rt.PathAppend, splitPathEntries(val)...)
		case "PATH":
			pre, app := splitPathWithPlaceholder(val)
			rt.PathPrepend = append(rt.PathPrepend, pre...)
			rt.PathAppend = append(rt.PathAppend, app...)
		default:
			rt.Vars[key] = val
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return rt, nil
}

// ApplyProcessPath merges PathPrepend and PathAppend into the current process's
// PATH environment variable while preserving existing entries and removing
// duplicates. Because safePath() later filters relative entries, this remains
// safe for child command execution.
func (rt *RuntimeEnv) ApplyProcessPath() {
	if rt == nil || (len(rt.PathPrepend) == 0 && len(rt.PathAppend) == 0) {
		return
	}
	merged := MergePath(os.Getenv("PATH"), rt.PathPrepend, rt.PathAppend)
	_ = os.Setenv("PATH", merged)
}

// MergePath combines prepend + existing + append entries separated by
// os.PathListSeparator, deduplicating while keeping the earliest occurrence.
func MergePath(existing string, prepend, appendEntries []string) string {
	sep := string(os.PathListSeparator)
	seen := make(map[string]struct{})
	var out []string
	add := func(entry string) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return
		}
		norm := entry
		if runtime.GOOS == "windows" {
			norm = strings.ToLower(strings.TrimRight(norm, `\/`))
		}
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, entry)
	}
	for _, p := range prepend {
		add(p)
	}
	for _, p := range strings.Split(existing, sep) {
		add(p)
	}
	for _, p := range appendEntries {
		add(p)
	}
	return strings.Join(out, sep)
}

func validDotEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func parseDotEnvValue(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return v[1 : len(v)-1]
		}
	}
	// Strip inline comment (" # ...") for unquoted values.
	if idx := strings.Index(v, " #"); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	}
	return v
}

func splitPathEntries(val string) []string {
	sep := string(os.PathListSeparator)
	raw := strings.Split(val, sep)
	var out []string
	for _, entry := range raw {
		entry = strings.TrimSpace(entry)
		entry = strings.Trim(entry, `"'`)
		if entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

// splitPathWithPlaceholder safely handles a direct PATH= line:
//   - If ${PATH} or %PATH% appears, entries before it are prepended and entries
//     after it are appended.
//   - If no placeholder appears, all entries are appended so the system PATH is
//     never accidentally wiped.
func splitPathWithPlaceholder(val string) (prepend, appendEntries []string) {
	upper := strings.ToUpper(val)
	for _, token := range []string{"${PATH}", "%PATH%", "$PATH"} {
		if idx := strings.Index(upper, token); idx >= 0 {
			before := val[:idx]
			after := val[idx+len(token):]
			return splitPathEntries(before), splitPathEntries(after)
		}
	}
	return nil, splitPathEntries(val)
}
