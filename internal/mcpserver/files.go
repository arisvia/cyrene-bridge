package mcpserver

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/arisvia/cyrene-bridge/internal/workspace"
)

// Limits. Each one exists because the result travels back through the model's
// context window and then through Cloudflare, which times out at 125 seconds.
const (
	// maxFileBytes is the largest file read_file will load whole. A line range
	// is streamed instead and is not subject to this limit.
	maxFileBytes = 256 << 10 // 256 KiB
	// maxRangeLines caps one read_file call that names a line range, so an
	// unbounded range cannot load a whole log into the context window. The
	// result reports the end_line it reached, which is where to continue.
	maxRangeLines = 2000
	// maxRangeBytes bounds one streamed range by content as well as by line
	// count. 2000 lines of 50 KiB would be 100 MB, which the whole-file path
	// refuses at 256 KiB; a range must not be a way around that.
	maxRangeBytes = 1 << 20 // 1 MiB
	// maxBatchFiles caps read_project_files.
	maxBatchFiles = 20
	// maxImageBytes caps read_image.
	maxImageBytes = 5 << 20 // 5 MiB
	// maxSearchResults caps search_files.
	maxSearchResults = 200
	// maxDirEntries caps list_directory before it starts reporting a total.
	maxDirEntries = 500
	// maxSearchFileBytes skips files larger than this during a search: a
	// minified bundle or a lockfile would otherwise dominate the walk.
	maxSearchFileBytes = 2 << 20 // 2 MiB
	// maxLineBytes is the longest line a scan will handle. Anything longer is
	// almost certainly not source, and the scanner would stall on it.
	maxLineBytes = 1 << 20 // 1 MiB
)

// skippedDirNames are directories list_directory and search_files never
// descend into. They hold dependencies or build output, never the code a
// question is about, and walking them would bury the answer.
var skippedDirNames = map[string]bool{
	".git":          true,
	"node_modules":  true,
	"vendor":        true,
	"dist":          true,
	"build":         true,
	"out":           true,
	"target":        true,
	".next":         true,
	".nuxt":         true,
	".svelte-kit":   true,
	".turbo":        true,
	".cache":        true,
	"__pycache__":   true,
	".venv":         true,
	"venv":          true,
	".tox":          true,
	".mypy_cache":   true,
	".pytest_cache": true,
	".gradle":       true,
	".idea":         true,
	".vscode":       true,
	"coverage":      true,
	".terraform":    true,
}

// ---------------------------------------------------------------- directory

type dirEntry struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"` // file | dir | symlink | other
	Size     int64  `json:"size,omitempty"`
	Modified int64  `json:"modified_unix,omitempty"`
	// Target is set for a symlink, and says where it points so the model can
	// tell an internal link from one that leaves the workspace.
	Target string `json:"target,omitempty"`
	// Children is set for a directory when the caller asked for one level of
	// depth beyond the listing.
	Children []dirEntry `json:"children,omitempty"`
	// NotListed says this directory was not walked, and why: the depth limit,
	// the shared entry budget, or a read error. Without it an entry with no
	// children is byte-identical to an empty directory, so the model would read
	// "not walked" as "nothing here".
	NotListed string `json:"not_listed,omitempty"`
}

type dirListing struct {
	Path      string     `json:"path"`
	Entries   []dirEntry `json:"entries"`
	Truncated bool       `json:"truncated,omitempty"`
	Total     int        `json:"total,omitempty"`
	// Skipped names the directories that were not descended into, so a model
	// does not conclude a directory is empty when it was merely not walked.
	Skipped []string `json:"skipped_dirs,omitempty"`
}

// maxTotalEntries caps the whole listing, not just one directory.
//
// maxDirEntries alone is per directory, so a wide tree at depth 3 could
// materialise on the order of 500^4 entries — a multi-megabyte response from a
// single call. This budget is shared across the recursion, so the depth is
// paid for out of one allowance rather than multiplied at every level.
const maxTotalEntries = 2000

// newBudget returns the entry allowance one list_directory call starts with.
func newBudget() *int {
	b := maxTotalEntries
	return &b
}

// listDir reads one directory. It never follows a symlink out of the
// workspace: a link is reported as a link.
//
// budget is the number of entries the whole call may still emit; it is threaded
// through the recursion so the cap applies to the response rather than to each
// directory in isolation.
func listDir(dir string, rel string, depth int, budget *int) (dirListing, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return dirListing{}, err
	}
	out := dirListing{Path: rel}
	skipped := map[string]bool{}

	for _, e := range entries {
		if len(out.Entries) >= maxDirEntries {
			out.Truncated = true
			out.Total = len(entries)
			break
		}
		if *budget <= 0 {
			out.Truncated = true
			out.Total = len(entries)
			break
		}
		name := e.Name()
		full := filepath.Join(dir, name)
		item := dirEntry{Name: name}
		*budget--

		switch {
		case e.Type()&os.ModeSymlink != 0:
			item.Kind = "symlink"
			if target, err := os.Readlink(full); err == nil {
				item.Target = target
			}
		case e.IsDir():
			item.Kind = "dir"
			switch {
			case skippedDirNames[strings.ToLower(name)]:
				skipped[name] = true
				item.NotListed = "dependency or build directory"
			case depth <= 0:
				// The caller did not ask for this level.
				item.NotListed = "depth limit"
			case *budget <= 0:
				// The shared budget ran out on this entry. Saying so is the
				// difference between "empty" and "not looked at".
				item.NotListed = "entry budget exhausted"
				out.Truncated = true
			default:
				child, err := listDir(full, filepath.Join(rel, name), depth-1, budget)
				if err != nil {
					item.NotListed = "could not be read"
				} else {
					item.Children = child.Entries
					if child.Truncated {
						out.Truncated = true
					}
				}
			}
		case e.Type().IsRegular():
			item.Kind = "file"
			if info, err := e.Info(); err == nil {
				item.Size = info.Size()
				item.Modified = info.ModTime().Unix()
			}
		default:
			item.Kind = "other"
		}
		out.Entries = append(out.Entries, item)
	}

	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.Kind == "dir" != (b.Kind == "dir") {
			return a.Kind == "dir"
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	for name := range skipped {
		out.Skipped = append(out.Skipped, name)
	}
	sort.Strings(out.Skipped)
	if out.Entries == nil {
		out.Entries = []dirEntry{}
	}
	return out, nil
}

// -------------------------------------------------------------------- files

// isBinary reports whether a file should be refused as binary. It looks at the
// first chunk for a NUL byte and for invalid UTF-8, which is what separates
// source from compiled output in practice.
//
// The chunk may end in the middle of a multi-byte rune, so a single truncated
// sequence at the very end is allowed. Genuinely invalid bytes are not:
// trimming until the remainder validates would accept any short input,
// because an empty slice is always valid UTF-8.
//
// FullRune distinguishes the two cases. On a truncated sequence it reports
// false (more bytes needed); on bytes that can never start or continue a
// rune it reports true, because no number of extra bytes would fix them.
func isBinary(head []byte) bool {
	if bytes.IndexByte(head, 0) >= 0 {
		return true
	}
	for i := 0; i < len(head); {
		r, size := utf8.DecodeRune(head[i:])
		if r != utf8.RuneError || size != 1 {
			i += size
			continue
		}
		// Invalid at i. Acceptable only as an incomplete tail.
		return utf8.FullRune(head[i:])
	}
	return false
}

type fileContent struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Lines is the file's total line count, and is only known when the whole
	// file was read. A streamed range stops as soon as it has what was asked
	// for, so it cannot report a total without reading the rest of the file.
	Lines     int `json:"lines,omitempty"`
	StartLine int `json:"start_line,omitempty"`
	EndLine   int `json:"end_line,omitempty"`
	// HasMore says whether more of the file follows end_line. It is what lets
	// the model page through a large log: read from end_line + 1 while it is
	// true.
	HasMore bool `json:"has_more,omitempty"`
	// Truncated says the scan stopped early, at a line longer than the scanner
	// buffer, so the range is incomplete.
	Truncated bool `json:"truncated,omitempty"`
	// Content carries line numbers so the model can quote a position without a
	// second call to find it.
	Content string `json:"content"`
	// State is what write_file and apply_patch compare against, so a file that
	// changed on disk since this read is refused rather than overwritten. It
	// is reported on every read, including a partial one, because a change to
	// the part that was read still has to be detectable.
	State *fileState `json:"state,omitempty"`
}

// readTextFile reads a file, or a line range of it.
//
// A line range is read by streaming: the file is scanned line by line and only
// the requested lines are kept, so a 3 MB log can be read 200 lines at a time
// without ever loading the whole thing. That is the difference between a
// usable tool for log analysis and a refusal that no argument can get past.
//
// Reading the whole file (no range) is still capped at maxFileBytes, because
// the whole content has to fit in the model's context window; the refusal
// then says how to read it in pieces instead.
func readTextFile(path, rel string, startLine, endLine int) (fileContent, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileContent{}, err
	}
	if !info.Mode().IsRegular() {
		return fileContent{}, fmt.Errorf("not a regular file")
	}

	// The state is taken once, before the content is read, so the value the
	// model gets back describes the file it was shown. A write that passes it
	// back is then refused if the file changed in between.
	//
	// Hashing reads the whole file, which is what the range path exists to
	// avoid: a 20 MB log read five lines at a time would be read in full on
	// every call. Past the hash limit the state falls back to size and
	// modification time, which still catches a concurrent edit and costs
	// nothing.
	state, err := snapshotFileBounded(path, info)
	if err != nil {
		return fileContent{}, err
	}

	var out fileContent
	if startLine <= 0 && endLine <= 0 {
		out, err = readWholeFile(path, rel, info)
	} else {
		out, err = readLineRange(path, rel, info, startLine, endLine)
	}
	if err != nil {
		return fileContent{}, err
	}
	out.State = &state
	return out, nil
}

// readWholeFile loads a file whole, up to maxFileBytes.
func readWholeFile(path, rel string, info os.FileInfo) (fileContent, error) {
	if info.Size() > maxFileBytes {
		return fileContent{}, &tooLargeError{size: info.Size(), limit: maxFileBytes}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fileContent{}, err
	}
	if isBinary(raw) {
		return fileContent{}, errBinaryFile
	}
	lines := splitLines(string(raw))
	return fileContent{
		Path: rel, Size: info.Size(), Lines: len(lines),
		Content: numberLines(lines, 1),
	}, nil
}

// readLineRange streams the file and returns only the requested lines.
//
// The line count is only known once the scan reaches the end, so a range that
// runs past the file is reported as "past the end" rather than silently
// truncated. A caller that wants to page forward reads the returned end_line
// and continues from there.
func readLineRange(path, rel string, info os.FileInfo, startLine, endLine int) (fileContent, error) {
	if startLine <= 0 {
		startLine = 1
	}
	if endLine > 0 && endLine < startLine {
		return fileContent{}, fmt.Errorf("end_line %d is before start_line %d", endLine, startLine)
	}
	// An unbounded or oversized range would still load too much into the
	// model's context, so cap it. The result reports the end_line it actually
	// reached, which is where the next call should start.
	if endLine <= 0 || endLine-startLine+1 > maxRangeLines {
		endLine = startLine + maxRangeLines - 1
	}

	f, err := os.Open(path)
	if err != nil {
		return fileContent{}, err
	}
	defer f.Close()

	// Sniff the head before scanning, so a binary file is refused rather than
	// returning whatever happens to be on its first lines.
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	if isBinary(head[:n]) {
		return fileContent{}, errBinaryFile
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fileContent{}, err
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)

	var kept []string
	lineNo := 0
	// A single line longer than the scanner buffer stops it, which would
	// otherwise look like the end of the file.
	var scanErr error
	stoppedAtRange := false
	// The line cap alone is not a size bound: 2000 lines of 50 KiB is 100 MB,
	// which the whole-file path would have refused at 256 KiB. A range is
	// bounded by bytes too, and the result says where it stopped.
	bytesKept := 0
	stoppedAtBytes := false
	for sc.Scan() {
		lineNo++
		if lineNo < startLine {
			continue
		}
		if lineNo > endLine {
			stoppedAtRange = true
			break
		}
		text := strings.TrimSuffix(sc.Text(), "\r")
		if bytesKept+len(text) > maxRangeBytes && len(kept) > 0 {
			stoppedAtBytes = true
			break
		}
		bytesKept += len(text)
		kept = append(kept, text)
	}
	if err := sc.Err(); err != nil {
		scanErr = err
	}

	if len(kept) == 0 {
		if scanErr != nil {
			return fileContent{}, fmt.Errorf("the file could not be scanned: %w", scanErr)
		}
		if lineNo == 0 {
			// An empty file: nothing to read, and saying so is more useful than
			// an error. The line numbers are left out rather than echoed back
			// from the request, which would claim a range of a file that has
			// no lines at all.
			return fileContent{Path: rel, Size: info.Size(), Lines: 0}, nil
		}
		return fileContent{}, fmt.Errorf("start_line %d is past the end of the file (%d lines scanned)", startLine, lineNo)
	}

	last := startLine + len(kept) - 1
	out := fileContent{
		Path: rel, Size: info.Size(),
		StartLine: startLine, EndLine: last,
		Content: numberLines(kept, startLine),
		// The loop stopped before the file did, so more follows. That is the
		// signal to page forward from end_line + 1.
		HasMore: stoppedAtRange || stoppedAtBytes,
		// A line longer than the buffer ended the scan before the range did.
		Truncated: scanErr != nil || stoppedAtBytes,
	}
	return out, nil
}

// splitLines normalises CRLF and drops the empty element a trailing newline
// produces, so line numbers match what an editor shows.
func splitLines(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// tooLargeError reports a file that is too big to read whole, and says what to
// do instead.
func (e *tooLargeError) Error() string {
	return fmt.Sprintf("file is %d bytes; the whole-file limit is %d. "+
		"Call read_file again with start_line and end_line to read it in pieces "+
		"(a range of up to %d lines at a time), or use search_files to find the lines you need",
		e.size, e.limit, maxRangeLines)
}

type tooLargeError struct {
	size  int64
	limit int64
}

var errBinaryFile = errors.New("file is binary; read_image handles images, and other binaries have no text form")

// numberLines prefixes each line with its number, right-aligned so the gutter
// stays readable.
func numberLines(lines []string, first int) string {
	width := len(fmt.Sprint(first + len(lines) - 1))
	var b strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&b, "%*d\t%s\n", width, first+i, line)
	}
	return b.String()
}

// ------------------------------------------------------------------- images

// imageTypes maps a magic-number prefix to a MIME type. The extension is not
// trusted: a .png that is really a script must not be returned as an image.
var imageTypes = []struct {
	magic   []byte
	mime    string
	offset  int
	extra   []byte
	extraAt int
}{
	{magic: []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, mime: "image/png"},
	{magic: []byte{0xff, 0xd8, 0xff}, mime: "image/jpeg"},
	{magic: []byte("GIF87a"), mime: "image/gif"},
	{magic: []byte("GIF89a"), mime: "image/gif"},
	// RIFF....WEBP: the size field sits between the two markers.
	{magic: []byte("RIFF"), mime: "image/webp", extra: []byte("WEBP"), extraAt: 8},
}

// sniffImage returns the MIME type of an image, or "" when the bytes are not
// one of the four supported formats.
func sniffImage(head []byte) string {
	for _, t := range imageTypes {
		if !bytes.HasPrefix(head, t.magic) {
			continue
		}
		if t.extra != nil {
			if len(head) < t.extraAt+len(t.extra) || !bytes.Equal(head[t.extraAt:t.extraAt+len(t.extra)], t.extra) {
				continue
			}
		}
		return t.mime
	}
	return ""
}

type imageInfo struct {
	Path   string `json:"path"`
	MIME   string `json:"mime_type"`
	Size   int64  `json:"size"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// imageDimensions reads the pixel size from the header. It is best effort: an
// unknown layout simply omits the numbers rather than failing the call.
func imageDimensions(mime string, data []byte) (w, h int) {
	switch mime {
	case "image/png":
		if len(data) >= 24 && bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G'}) {
			return int(binary.BigEndian.Uint32(data[16:20])), int(binary.BigEndian.Uint32(data[20:24]))
		}
	case "image/gif":
		if len(data) >= 10 {
			return int(binary.LittleEndian.Uint16(data[6:8])), int(binary.LittleEndian.Uint16(data[8:10]))
		}
	case "image/jpeg":
		// Walk the segments to the first SOFn marker.
		i := 2
		for i+9 < len(data) {
			if data[i] != 0xff {
				i++
				continue
			}
			marker := data[i+1]
			if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
				return int(binary.BigEndian.Uint16(data[i+7 : i+9])), int(binary.BigEndian.Uint16(data[i+5 : i+7]))
			}
			segLen := int(binary.BigEndian.Uint16(data[i+2 : i+4]))
			if segLen < 2 {
				break
			}
			i += 2 + segLen
		}
	}
	return 0, 0
}

// ------------------------------------------------------------------- search

type searchHit struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type searchResult struct {
	Pattern string      `json:"pattern"`
	Hits    []searchHit `json:"hits"`
	// Truncated means matches were dropped, not merely that the limit was
	// reached: a search that returns exactly the limit with nothing left to
	// find is complete. A model that stops on Truncated would otherwise miss a
	// match whenever the count lands on the boundary.
	Truncated bool `json:"truncated,omitempty"`
	// FilesScanned and FilesSkipped let the model tell "no match" from "did not
	// look": a binary-heavy directory that was skipped should not read as an
	// absence of the pattern.
	FilesScanned int `json:"files_scanned"`
	FilesSkipped int `json:"files_skipped,omitempty"`
	// DirsPruned names the dependency and build directories that were not
	// walked. Without it, a pruned directory reads as an absence of the
	// pattern, which is the mistake skipped_dirs exists to prevent in
	// list_directory.
	DirsPruned []string `json:"dirs_pruned,omitempty"`
	// Unreadable names directories the walk could not enter, so a result that
	// says "no match" does not hide a subtree that was never searched.
	Unreadable []string `json:"unreadable_dirs,omitempty"`
	// TimedOut says the walk stopped at the time budget rather than at the end
	// of the tree, so an empty result means "not finished", not "not there".
	TimedOut bool `json:"timed_out,omitempty"`
	// Scanned is the subtree that was searched, relative to the workspace.
	Scanned string `json:"scanned"`
}

// searchOptions carries what a search needs beyond the pattern.
type searchOptions struct {
	// includeIgnored walks dependency and build directories too. The default
	// is to skip them, because walking node_modules on a real repository turns
	// a 150 ms search into 14 seconds — but a log directory is exactly where a
	// question is sometimes aimed, so the caller has to be able to say so.
	//
	// It never lifts the guard's own refusals: .git and the bridge state
	// directory stay unreadable whatever the caller asks for.
	includeIgnored bool
	// deadline bounds the walk. Reaching it ends the search with what has been
	// found so far rather than running into Cloudflare's 125 second read
	// timeout with nothing to show.
	deadline time.Time
	// guard decides which paths must not be opened. A nil guard means no
	// protection check, which only the unit tests use.
	guard *workspace.Guard
	// wsRoot is the workspace root, so hit paths are reported relative to it
	// rather than to the subtree being searched. A path relative to the subtree
	// cannot be fed back to read_file, which resolves against the workspace.
	wsRoot string
}

// searchBudget is how long one search may walk before it returns what it has.
// The foreground budget for a tool call is 45 seconds; this leaves room for
// the response to be written and read.
const searchBudget = 10 * time.Second

// searchFiles walks root looking for pattern. The walk never leaves the
// workspace: symlinked directories are not followed, so a link cannot be used
// to pull in a tree outside.
func searchFiles(root, rel string, re *regexp.Regexp, glob string, limit int, opts searchOptions) (searchResult, error) {
	if limit <= 0 || limit > maxSearchResults {
		limit = maxSearchResults
	}
	out := searchResult{Pattern: re.String(), Hits: []searchHit{}, Scanned: rel}
	if glob != "" && !isGlobSafe(glob) {
		return out, errors.New("glob must not contain a path separator or a parent reference")
	}

	pruned := map[string]bool{}
	unreadable := map[string]bool{}
	// hitLimit records that the limit was reached; whether anything was
	// actually dropped is decided after the walk.
	hitLimit := false

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// An unreadable directory must not abort the whole search, but it
			// must be reported: a result that says "no match" would otherwise
			// hide a subtree that was never searched.
			if d != nil && d.IsDir() {
				unreadable[relToBase(opts.wsRoot, path)] = true
				return filepath.SkipDir
			}
			unreadable[relToBase(opts.wsRoot, path)] = true
			return nil
		}
		if !opts.deadline.IsZero() && time.Now().After(opts.deadline) {
			out.TimedOut = true
			return filepath.SkipAll
		}
		if d.IsDir() {
			// The guard's refusals apply whatever the caller asked for: .git
			// and the bridge state directory hold credentials and are never
			// searched, so include_ignored cannot be used to reach them.
			if opts.guard != nil && path != root {
				if perr := opts.guard.IsProtected(path); perr != nil {
					pruned[relToBase(opts.wsRoot, path)] = true
					return filepath.SkipDir
				}
			}
			// A skipped directory is only skipped when the caller has not asked
			// for everything. An explicitly requested subtree is never pruned,
			// which is what makes searching a log directory possible.
			if path != root && !opts.includeIgnored && skippedDirNames[strings.ToLower(d.Name())] {
				pruned[relToBase(opts.wsRoot, path)] = true
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			// Symlinks and devices are not followed.
			return nil
		}
		if opts.guard != nil {
			// A file inside .git, or the state directory itself, is refused
			// even when reached directly rather than through a pruned parent.
			if perr := opts.guard.IsProtected(path); perr != nil {
				out.FilesSkipped++
				return nil
			}
		}

		// Hit paths are relative to the workspace, not to the subtree being
		// searched: read_file resolves against the workspace, so a subtree
		// relative path would silently read a different file when one of the
		// same name exists at the root.
		base := opts.wsRoot
		if base == "" {
			base = root
		}
		relPath, relErr := filepath.Rel(base, path)
		if relErr != nil {
			return nil
		}
		relPath = filepath.ToSlash(relPath)
		if glob != "" {
			if ok, _ := filepath.Match(glob, filepath.Base(relPath)); !ok {
				return nil
			}
		}
		info, infoErr := d.Info()
		if infoErr != nil || info.Size() > maxSearchFileBytes {
			out.FilesSkipped++
			return nil
		}

		f, openErr := os.Open(path)
		if openErr != nil {
			out.FilesSkipped++
			return nil
		}
		defer f.Close()

		head := make([]byte, 512)
		n, _ := io.ReadFull(f, head)
		if isBinary(head[:n]) {
			out.FilesSkipped++
			return nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			out.FilesSkipped++
			return nil
		}

		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
		lineNo := 0
		scanned := false
		for sc.Scan() {
			lineNo++
			if !scanned {
				// Counted once the first line is read, so a file whose scan
				// fails immediately is not counted as both scanned and skipped.
				scanned = true
				out.FilesScanned++
			}
			line := sc.Text()
			if !re.MatchString(line) {
				continue
			}
			if len(out.Hits) >= limit {
				// There was another match and no room for it.
				hitLimit = true
				return filepath.SkipAll
			}
			out.Hits = append(out.Hits, searchHit{Path: relPath, Line: lineNo, Text: truncateLine(line)})
		}
		if sc.Err() != nil {
			// A line longer than the buffer stops the scanner; count the file
			// as skipped and move on rather than failing the search.
			out.FilesSkipped++
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	// Truncated means something was dropped. Reaching the limit with nothing
	// beyond it is a complete answer.
	out.Truncated = hitLimit
	for name := range pruned {
		out.DirsPruned = append(out.DirsPruned, name)
	}
	sort.Strings(out.DirsPruned)
	for name := range unreadable {
		out.Unreadable = append(out.Unreadable, name)
	}
	sort.Strings(out.Unreadable)
	return out, nil
}

// relToBase reports a path relative to base for display, falling back to the
// absolute path when the two are unrelated.
func relToBase(base, path string) string {
	if base == "" {
		return filepath.ToSlash(path)
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

// isGlobSafe keeps a glob to a single path segment, so it cannot be used to
// reach outside the workspace or to match a parent directory.
func isGlobSafe(glob string) bool {
	if glob == "" {
		return false
	}
	if strings.ContainsAny(glob, `/\`) {
		return false
	}
	return !strings.Contains(glob, "..")
}

// truncateLine caps a matched line, because a minified file would otherwise
// return a single enormous line.
func truncateLine(s string) string {
	const max = 500
	if len(s) <= max {
		return s
	}
	// Do not cut a rune in half.
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
