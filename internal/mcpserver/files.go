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
	"unicode/utf8"
)

// Limits. Each one exists because the result travels back through the model's
// context window and then through Cloudflare, which times out at 125 seconds.
const (
	// maxFileBytes is the largest file read_file will load whole.
	maxFileBytes = 256 << 10 // 256 KiB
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
	// maxLineBytes is the longest line a search will scan. Anything longer is
	// almost certainly not source, and scanning it would stall the walk.
	maxLineBytes = 4096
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

// listDir reads one directory. It never follows a symlink out of the
// workspace: a link is reported as a link.
func listDir(dir string, rel string, depth int) (dirListing, error) {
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
		name := e.Name()
		full := filepath.Join(dir, name)
		item := dirEntry{Name: name}

		switch {
		case e.Type()&os.ModeSymlink != 0:
			item.Kind = "symlink"
			if target, err := os.Readlink(full); err == nil {
				item.Target = target
			}
		case e.IsDir():
			item.Kind = "dir"
			if skippedDirNames[strings.ToLower(name)] {
				skipped[name] = true
			} else if depth > 0 {
				child, err := listDir(full, filepath.Join(rel, name), depth-1)
				if err == nil {
					item.Children = child.Entries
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
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Lines     int    `json:"lines"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	// Content carries line numbers so the model can quote a position without a
	// second call to find it.
	Content string `json:"content"`
}

// readTextFile loads a file, optionally a line range. The whole file is read
// when no range is given; a range is taken from the loaded text, so a caller
// cannot use it to read past the size limit.
func readTextFile(path, rel string, startLine, endLine int) (fileContent, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileContent{}, err
	}
	if !info.Mode().IsRegular() {
		return fileContent{}, fmt.Errorf("not a regular file")
	}
	if info.Size() > maxFileBytes {
		return fileContent{}, fmt.Errorf("file is %d bytes; the limit is %d. Read a subdirectory or ask the owner to split it",
			info.Size(), maxFileBytes)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return fileContent{}, err
	}
	if isBinary(raw) {
		return fileContent{}, errors.New("file is binary; read_image handles images, and other binaries have no text form")
	}

	// Normalise line endings so line numbers match what an editor shows.
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	// A trailing newline produces an empty final element that is not a line.
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	total := len(lines)

	if startLine <= 0 && endLine <= 0 {
		return fileContent{
			Path: rel, Size: info.Size(), Lines: total,
			Content: numberLines(lines, 1),
		}, nil
	}

	if startLine <= 0 {
		startLine = 1
	}
	if endLine <= 0 || endLine > total {
		endLine = total
	}
	if startLine > total {
		return fileContent{}, fmt.Errorf("start_line %d is past the end of the file (%d lines)", startLine, total)
	}
	if endLine < startLine {
		return fileContent{}, fmt.Errorf("end_line %d is before start_line %d", endLine, startLine)
	}
	return fileContent{
		Path: rel, Size: info.Size(), Lines: total,
		StartLine: startLine, EndLine: endLine,
		Content: numberLines(lines[startLine-1:endLine], startLine),
	}, nil
}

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
	Pattern   string      `json:"pattern"`
	Hits      []searchHit `json:"hits"`
	Truncated bool        `json:"truncated,omitempty"`
	// FilesScanned and FilesSkipped let the model tell "no match" from "did not
	// look": a binary-heavy directory that was skipped should not read as an
	// absence of the pattern.
	FilesScanned int `json:"files_scanned"`
	FilesSkipped int `json:"files_skipped,omitempty"`
}

// searchFiles walks root looking for pattern. The walk never leaves the
// workspace: symlinked directories are not followed, so a link cannot be used
// to pull in a tree outside.
func searchFiles(root, rel string, re *regexp.Regexp, glob string, limit int) (searchResult, error) {
	if limit <= 0 || limit > maxSearchResults {
		limit = maxSearchResults
	}
	out := searchResult{Pattern: re.String(), Hits: []searchHit{}}
	if glob != "" && !isGlobSafe(glob) {
		return out, errors.New("glob must not contain a path separator or a parent reference")
	}

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// An unreadable directory must not abort the whole search.
			return nil
		}
		if d.IsDir() {
			if path != root && skippedDirNames[strings.ToLower(d.Name())] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			// Symlinks and devices are not followed.
			return nil
		}
		relPath, relErr := filepath.Rel(root, path)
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
		out.FilesScanned++

		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			if !re.MatchString(line) {
				continue
			}
			out.Hits = append(out.Hits, searchHit{Path: relPath, Line: lineNo, Text: truncateLine(line)})
			if len(out.Hits) >= limit {
				out.Truncated = true
				return filepath.SkipAll
			}
		}
		if sc.Err() != nil {
			// A line longer than the buffer stops the scanner; count the file
			// as scanned and move on rather than failing the search.
			out.FilesSkipped++
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	return out, nil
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
