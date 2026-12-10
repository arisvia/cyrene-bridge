package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "README.md"), "# title\n\nbody line\n")
	mustWrite(t, filepath.Join(root, "src", "main.go"), "package main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n")
	mustWrite(t, filepath.Join(root, "src", "util.go"), "package main\n\n// helper does nothing\nfunc helper() {}\n")
	mustWrite(t, filepath.Join(root, "docs", "guide.md"), "guide\n")
	// Directories that must be skipped by a walk.
	mustWrite(t, filepath.Join(root, "node_modules", "dep", "index.js"), "needle\n")
	mustWrite(t, filepath.Join(root, ".git", "config"), "[core]\n")
	return root
}

// ------------------------------------------------------------------- listDir

func TestListDirListsEntriesAndSortsDirectoriesFirst(t *testing.T) {
	root := newProject(t)
	got, err := listDir(root, ".", 0, newBudget())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) == 0 {
		t.Fatal("no entries returned")
	}
	// Directories come before files, so a model reading the top of the list
	// sees the structure first.
	seenFile := false
	for _, e := range got.Entries {
		if e.Kind == "dir" {
			if seenFile {
				t.Errorf("directory %q listed after a file", e.Name)
			}
			continue
		}
		seenFile = true
	}
	names := map[string]bool{}
	for _, e := range got.Entries {
		names[e.Name] = true
	}
	for _, want := range []string{"README.md", "src", "docs"} {
		if !names[want] {
			t.Errorf("entry %q missing from %v", want, names)
		}
	}
	// The skipped directories are named rather than silently absent.
	if len(got.Skipped) == 0 {
		t.Error("skipped directories were not reported")
	}
}

func TestListDirSkipsDependencyDirectories(t *testing.T) {
	root := newProject(t)
	got, err := listDir(root, ".", 0, newBudget())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range got.Entries {
		if e.Name == "node_modules" || e.Name == ".git" {
			if len(e.Children) != 0 {
				t.Errorf("%s was walked despite being a dependency directory", e.Name)
			}
		}
	}
}

func TestListDirDepthIncludesChildren(t *testing.T) {
	root := newProject(t)
	got, err := listDir(root, ".", 1, newBudget())
	if err != nil {
		t.Fatal(err)
	}
	var src *dirEntry
	for i := range got.Entries {
		if got.Entries[i].Name == "src" {
			src = &got.Entries[i]
		}
	}
	if src == nil {
		t.Fatal("src not found")
	}
	if len(src.Children) != 2 {
		t.Errorf("src has %d children, want 2", len(src.Children))
	}
}

// ---------------------------------------------------------------- readTextFile

func TestReadTextFileNumbersLines(t *testing.T) {
	root := newProject(t)
	got, err := readTextFile(filepath.Join(root, "src", "main.go"), "src/main.go", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lines != 5 {
		t.Errorf("Lines = %d, want 5", got.Lines)
	}
	if !strings.Contains(got.Content, "1\tpackage main") {
		t.Errorf("content is not line-numbered:\n%s", got.Content)
	}
	if !strings.Contains(got.Content, "5\t}") {
		t.Errorf("last line missing:\n%s", got.Content)
	}
}

func TestReadTextFileLineRange(t *testing.T) {
	root := newProject(t)
	path := filepath.Join(root, "src", "main.go")
	got, err := readTextFile(path, "src/main.go", 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	if got.StartLine != 3 || got.EndLine != 4 {
		t.Errorf("range = %d-%d, want 3-4", got.StartLine, got.EndLine)
	}
	if !strings.Contains(got.Content, "3\tfunc main() {") {
		t.Errorf("range content wrong:\n%s", got.Content)
	}
	if strings.Contains(got.Content, "package main") {
		t.Errorf("range leaked a line outside the range:\n%s", got.Content)
	}
	// A streamed range stops as soon as it has what was asked for, so it
	// cannot report a total line count. It reports whether more follows
	// instead, which is what paging forward needs.
	if got.Lines != 0 {
		t.Errorf("Lines = %d, want it omitted for a streamed range", got.Lines)
	}
	// The file has 5 lines and the range stopped at 4, so one line follows.
	if !got.HasMore {
		t.Error("HasMore = false, but line 5 follows end_line 4")
	}
}

// A range that stops before the end of the file must say so, or the model
// cannot tell a complete answer from the first page of many.
func TestReadTextFileRangeReportsMoreToCome(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "long.txt")
	var b strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	mustWrite(t, path, b.String())

	got, err := readTextFile(path, "long.txt", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got.StartLine != 1 || got.EndLine != 10 {
		t.Errorf("range = %d-%d, want 1-10", got.StartLine, got.EndLine)
	}
	if !got.HasMore {
		t.Error("HasMore = false, but 90 lines follow")
	}
	if strings.Contains(got.Content, "line 11") {
		t.Errorf("range leaked a line past end_line:\n%s", got.Content)
	}

	// Reading the last page must not claim there is more.
	last, err := readTextFile(path, "long.txt", 95, 100)
	if err != nil {
		t.Fatal(err)
	}
	if last.HasMore {
		t.Error("HasMore = true on the final page")
	}
}

func TestReadTextFileRejectsBadRanges(t *testing.T) {
	root := newProject(t)
	path := filepath.Join(root, "src", "main.go")
	for _, tc := range []struct{ start, end int }{{99, 0}, {4, 2}} {
		if _, err := readTextFile(path, "src/main.go", tc.start, tc.end); err == nil {
			t.Errorf("range %d-%d was accepted", tc.start, tc.end)
		}
	}
}

func TestReadTextFileNormalisesCRLF(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "win.txt")
	mustWrite(t, path, "one\r\ntwo\r\nthree\r\n")
	got, err := readTextFile(path, "win.txt", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lines != 3 {
		t.Errorf("Lines = %d, want 3", got.Lines)
	}
	if strings.Contains(got.Content, "\r") {
		t.Errorf("carriage returns survived:\n%q", got.Content)
	}
}

func TestReadTextFileRefusesBinary(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "blob.bin")
	if err := os.WriteFile(path, []byte{0x00, 0x01, 0x02, 'a'}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readTextFile(path, "blob.bin", 0, 0); err == nil {
		t.Error("a file with a NUL byte was read as text")
	}
}

func TestReadTextFileRefusesOversizedFiles(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "big.txt")
	big := strings.Repeat("x", maxFileBytes+1)
	mustWrite(t, path, big)
	_, err := readTextFile(path, "big.txt", 0, 0)
	if err == nil {
		t.Fatal("an oversized file was read whole")
	}
	// The message has to tell the model what to do instead.
	for _, want := range []string{"start_line", "end_line"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}

// The point of streaming: a file far past the whole-file limit can still be
// read a range at a time. This is what makes log analysis possible at all.
func TestReadTextFileReadsRangesOfOversizedFiles(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "logcat.txt")
	var b strings.Builder
	for i := 1; i <= 40000; i++ {
		fmt.Fprintf(&b, "12-10 10:%02d:%02d.000  I tag: line %d padding %s\n", i/60%60, i%60, i, strings.Repeat("x", 40))
	}
	mustWrite(t, path, b.String())

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= maxFileBytes {
		t.Fatalf("fixture is %d bytes, must exceed the %d whole-file limit", info.Size(), maxFileBytes)
	}

	// Whole-file read is still refused.
	if _, err := readTextFile(path, "logcat.txt", 0, 0); err == nil {
		t.Error("the oversized file was read whole")
	}

	// A range works, and reports the lines it was asked for.
	got, err := readTextFile(path, "logcat.txt", 1000, 1010)
	if err != nil {
		t.Fatalf("reading a range of an oversized file: %v", err)
	}
	if got.StartLine != 1000 || got.EndLine != 1010 {
		t.Errorf("range = %d-%d, want 1000-1010", got.StartLine, got.EndLine)
	}
	if !strings.Contains(got.Content, "line 1000") {
		t.Errorf("range content missing line 1000:\n%s", got.Content)
	}
	if !strings.Contains(got.Content, "line 1010") {
		t.Errorf("range content missing line 1010:\n%s", got.Content)
	}
	if strings.Contains(got.Content, "line 999") || strings.Contains(got.Content, "line 1011") {
		t.Errorf("range leaked lines outside it:\n%s", got.Content)
	}
	if !got.HasMore {
		t.Error("HasMore = false, but the file continues")
	}

	// A range near the end works too.
	tail, err := readTextFile(path, "logcat.txt", 39995, 40000)
	if err != nil {
		t.Fatalf("reading the tail: %v", err)
	}
	if tail.HasMore {
		t.Error("HasMore = true at the end of the file")
	}
}

// An unbounded range must still be capped, or it would load the whole log.
func TestReadTextFileCapsAnUnboundedRange(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "long.txt")
	var b strings.Builder
	for i := 1; i <= maxRangeLines+500; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	mustWrite(t, path, b.String())

	got, err := readTextFile(path, "long.txt", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.EndLine != maxRangeLines {
		t.Errorf("EndLine = %d, want the cap at %d", got.EndLine, maxRangeLines)
	}
	if !got.HasMore {
		t.Error("HasMore = false, but the range was capped")
	}
}

// A binary file must be refused even when a range is requested, so a range
// cannot be used to read the first lines of a binary.
func TestReadTextFileRefusesBinaryWithARange(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "blob.bin")
	if err := os.WriteFile(path, append([]byte{0x00, 0x01}, []byte("text after\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readTextFile(path, "blob.bin", 1, 10); err == nil {
		t.Error("a binary file was read through a line range")
	}
}

func TestReadTextFileRefusesADirectory(t *testing.T) {
	root := newProject(t)
	if _, err := readTextFile(filepath.Join(root, "src"), "src", 0, 0); err == nil {
		t.Error("a directory was read as a file")
	}
}

// ---------------------------------------------------------------- sniffImage

func TestSniffImageRecognisesFormats(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13}
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0, 16}
	gif := []byte("GIF89a\x01\x00\x01\x00")
	webp := append([]byte("RIFF"), []byte{0, 0, 0, 0}...)
	webp = append(webp, []byte("WEBPVP8 ")...)

	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"png", png, "image/png"},
		{"jpeg", jpeg, "image/jpeg"},
		{"gif", gif, "image/gif"},
		{"webp", webp, "image/webp"},
		{"text", []byte("package main\n"), ""},
		{"empty", nil, ""},
	} {
		if got := sniffImage(tc.data); got != tc.want {
			t.Errorf("sniffImage(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A RIFF file that is not WebP (a WAV, say) must not be accepted as an image.
func TestSniffImageRejectsOtherRIFF(t *testing.T) {
	wav := append([]byte("RIFF"), []byte{0, 0, 0, 0}...)
	wav = append(wav, []byte("WAVEfmt ")...)
	if got := sniffImage(wav); got != "" {
		t.Errorf("sniffImage(WAV) = %q, want empty", got)
	}
}

func TestImageDimensions(t *testing.T) {
	// A PNG header with width 8 and height 4.
	png := make([]byte, 24)
	copy(png, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	png[16], png[17], png[18], png[19] = 0, 0, 0, 8
	png[20], png[21], png[22], png[23] = 0, 0, 0, 4
	if w, h := imageDimensions("image/png", png); w != 8 || h != 4 {
		t.Errorf("png dimensions = %dx%d, want 8x4", w, h)
	}
	gif := []byte("GIF89a\x08\x00\x04\x00")
	if w, h := imageDimensions("image/gif", gif); w != 8 || h != 4 {
		t.Errorf("gif dimensions = %dx%d, want 8x4", w, h)
	}
}

// --------------------------------------------------------------- searchFiles

func TestSearchFilesFindsMatches(t *testing.T) {
	root := newProject(t)
	res, err := searchFiles(root, ".", regexp.MustCompile(`func\s+\w+`), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 2 {
		t.Errorf("hits = %d, want 2: %+v", len(res.Hits), res.Hits)
	}
	for _, h := range res.Hits {
		if h.Line <= 0 {
			t.Errorf("hit has no line number: %+v", h)
		}
		if !strings.Contains(h.Text, "func") {
			t.Errorf("hit text does not contain the match: %q", h.Text)
		}
	}
}

func TestSearchFilesSkipsDependencyDirectories(t *testing.T) {
	root := newProject(t)
	// node_modules contains the same needle; it must not appear.
	res, err := searchFiles(root, ".", regexp.MustCompile(`needle`), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 0 {
		t.Errorf("hits from a skipped directory: %+v", res.Hits)
	}
}

func TestSearchFilesGlobRestrictsNames(t *testing.T) {
	root := newProject(t)
	res, err := searchFiles(root, ".", regexp.MustCompile(`package main`), "*.go", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if !strings.HasSuffix(h.Path, ".go") {
			t.Errorf("glob *.go matched %q", h.Path)
		}
	}
	if len(res.Hits) == 0 {
		t.Error("glob search found nothing, expected the two .go files")
	}
}

func TestSearchFilesRejectsUnsafeGlobs(t *testing.T) {
	root := newProject(t)
	for _, glob := range []string{"../*", "src/*.go", `src\*.go`, "a/../b"} {
		_, err := searchFiles(root, ".", regexp.MustCompile("x"), glob, 0, searchOptions{})
		if err == nil {
			t.Errorf("glob %q was accepted", glob)
		}
	}
}

func TestSearchFilesHonoursTheResultLimit(t *testing.T) {
	root := t.TempDir()
	for i := range 50 {
		mustWrite(t, filepath.Join(root, "f"+string(rune('a'+i%26))+string(rune('0'+i/26))+".txt"), "needle\nneedle\n")
	}
	res, err := searchFiles(root, ".", regexp.MustCompile("needle"), "", 5, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 5 {
		t.Errorf("hits = %d, want 5", len(res.Hits))
	}
	if !res.Truncated {
		t.Error("Truncated should be set when the limit is reached")
	}
}

func TestSearchFilesCountsScannedAndSkipped(t *testing.T) {
	root := newProject(t)
	if err := os.WriteFile(filepath.Join(root, "blob.bin"), []byte{0, 1, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := searchFiles(root, ".", regexp.MustCompile("nothing-matches-this"), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.FilesScanned == 0 {
		t.Error("FilesScanned is zero, so an empty result cannot be distinguished from no search")
	}
	if res.FilesSkipped == 0 {
		t.Error("the binary file should have been counted as skipped")
	}
}

// A file with no match must not be reported as a hit, and the result must
// still say the file was looked at.
func TestSearchFilesDistinguishesAbsentFromUnsearched(t *testing.T) {
	root := newProject(t)
	res, err := searchFiles(root, ".", regexp.MustCompile("zzz-not-present"), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 0 {
		t.Errorf("unexpected hits: %+v", res.Hits)
	}
	if res.FilesScanned < 3 {
		t.Errorf("FilesScanned = %d, want the text files to have been scanned", res.FilesScanned)
	}
}

func TestSearchFilesSkipsOversizedFiles(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "huge.txt"), strings.Repeat("needle\n", maxSearchFileBytes/7+10))
	res, err := searchFiles(root, ".", regexp.MustCompile("needle"), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 0 {
		t.Errorf("an oversized file was searched: %d hits", len(res.Hits))
	}
	if res.FilesSkipped == 0 {
		t.Error("the oversized file should have been counted as skipped")
	}
}

func TestSearchFilesTruncatesLongLines(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "min.js"), "needle"+strings.Repeat("x", 5000))
	res, err := searchFiles(root, ".", regexp.MustCompile("needle"), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 {
		t.Fatalf("hits = %d, want 1", len(res.Hits))
	}
	if len(res.Hits[0].Text) > 600 {
		t.Errorf("matched line was not truncated: %d bytes", len(res.Hits[0].Text))
	}
}

func TestSearchFilesDoesNotFollowSymlinkedDirectories(t *testing.T) {
	root := newProject(t)
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "leak.txt"), "needle\n")
	link := filepath.Join(root, "linked")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("this platform cannot create symlinks: %v", err)
	}
	res, err := searchFiles(root, ".", regexp.MustCompile("needle"), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Hits {
		if strings.Contains(h.Path, "linked") {
			t.Errorf("the walk followed a symlinked directory: %+v", h)
		}
	}
}

// A log directory is exactly where a question is sometimes aimed, so the
// caller has to be able to opt into walking .cache and node_modules.
func TestSearchFilesIncludeIgnored(t *testing.T) {
	root := newProject(t)
	mustWrite(t, filepath.Join(root, ".cache", "boot", "logcat.txt"), "FATAL: needle in the log\n")
	mustWrite(t, filepath.Join(root, "node_modules", "dep", "index.js"), "needle in a dependency\n")

	// Default: both are pruned, so nothing is found.
	def, err := searchFiles(root, ".", regexp.MustCompile("needle"), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(def.Hits) != 0 {
		t.Errorf("default search walked a skipped directory: %+v", def.Hits)
	}

	// Opted in: both are found.
	all, err := searchFiles(root, ".", regexp.MustCompile("needle"), "", 0, searchOptions{includeIgnored: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Hits) != 2 {
		t.Errorf("include_ignored search found %d hits, want 2: %+v", len(all.Hits), all.Hits)
	}
}

// A search that runs out of time must say so, or an empty result reads as an
// absence when it only means "did not finish".
func TestSearchFilesReportsTimeout(t *testing.T) {
	root := t.TempDir()
	for i := range 40 {
		mustWrite(t, filepath.Join(root, fmt.Sprintf("f%d.txt", i)), "needle\n")
	}
	res, err := searchFiles(root, ".", regexp.MustCompile("needle"), "", 0, searchOptions{
		deadline: time.Now().Add(-time.Second), // already past
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut {
		t.Error("TimedOut = false, but the deadline had already passed")
	}
	if len(res.Hits) != 0 {
		t.Errorf("a search that timed out immediately returned %d hits", len(res.Hits))
	}
}

// The scanned subtree is reported, so the model knows what was and was not
// searched.
func TestSearchFilesReportsWhatItScanned(t *testing.T) {
	root := newProject(t)
	res, err := searchFiles(filepath.Join(root, "src"), "src", regexp.MustCompile("package"), "", 0, searchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != "src" {
		t.Errorf("Scanned = %q, want src", res.Scanned)
	}
	for _, h := range res.Hits {
		if strings.HasPrefix(h.Path, "..") || filepath.IsAbs(h.Path) {
			t.Errorf("hit path is not relative to the scanned subtree: %q", h.Path)
		}
	}
}

// --------------------------------------------------------------- isBinary

func TestIsBinary(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"text", []byte("package main\n"), false},
		{"empty", nil, false},
		{"nul", []byte{'a', 0, 'b'}, true},
		{"invalid utf8", []byte{0xff, 0xfe, 0xfd}, true},
		{"utf8 multibyte", []byte("héllo 世界"), false},
		// A valid rune split across the chunk boundary must not read as binary.
		{"truncated rune", []byte{'a', 0xe4, 0xb8}, false},
	}
	for _, tc := range cases {
		if got := isBinary(tc.data); got != tc.want {
			t.Errorf("isBinary(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// ------------------------------------------------------------- tool results

// A denied call must be an error result with something the model can act on,
// not a JSON-RPC failure: the platform treats the latter as a broken server.
func TestToolErrorShapes(t *testing.T) {
	res := toolError("read_file", errDenied{"no permission"})
	if !res.IsError {
		t.Error("a denial must set IsError")
	}
	if len(res.Content) != 1 {
		t.Fatalf("content = %d blocks, want 1", len(res.Content))
	}
	text := res.Content[0].(*mcp.TextContent).Text
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("result is not JSON: %v", err)
	}
	if payload["status"] != "denied" {
		t.Errorf("status = %v, want denied", payload["status"])
	}
	if payload["next_step"] == nil || payload["next_step"] == "" {
		t.Error("a denial must carry a next_step")
	}
	if payload["message"] != "no permission" {
		t.Errorf("message = %v, want the denial text", payload["message"])
	}
}

// A failing entry in a batch must not hand out the absolute layout of the
// machine alongside the other files' contents.
func TestSafeErrorTextDropsAbsolutePaths(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, "deep", "secret.txt")
	mustWrite(t, secret, "x\n")

	// The shape os.Open produces on a missing file.
	_, err := os.Open(filepath.Join(root, "deep", "missing.txt"))
	if err == nil {
		t.Fatal("expected an error opening a missing file")
	}
	if !strings.Contains(err.Error(), root) {
		t.Fatalf("the raw error does not contain the path, so the test proves nothing: %v", err)
	}
	got := safeErrorText(err)
	if strings.Contains(got, root) || strings.Contains(got, "missing.txt") {
		t.Errorf("safeErrorText leaked a path: %q", got)
	}
	if got == "" {
		t.Error("safeErrorText returned an empty message")
	}
}

func TestSafeErrorTextKeepsSentinelMessages(t *testing.T) {
	// The guard's own errors are already workspace-relative and say what to
	// do, so they must survive redaction intact.
	for _, err := range []error{
		workspace.ErrNotFound,
		workspace.ErrOutsideWorkspace,
		workspace.ErrProtectedPath,
		workspace.ErrInvalidPath,
	} {
		if got := safeErrorText(err); got != err.Error() {
			t.Errorf("safeErrorText(%v) = %q, want it unchanged", err, got)
		}
	}
}

// A search pattern is free-form text the model wrote out of what it has read,
// so it must not reach the audit table verbatim.
func TestPatternForAuditDoesNotStoreThePattern(t *testing.T) {
	secret := `password\s*=\s*hunter2`
	got := patternForAudit(secret)
	if strings.Contains(got, "hunter2") || strings.Contains(got, "password") {
		t.Errorf("patternForAudit leaked the pattern: %q", got)
	}
	// It still has to distinguish one search from another.
	if patternForAudit(secret) != patternForAudit(secret) {
		t.Error("patternForAudit is not deterministic")
	}
	if patternForAudit("a") == patternForAudit("b") {
		t.Error("different patterns produced the same digest")
	}
}

// The entry cap is per directory, so without a shared budget a wide tree at
// depth 3 could emit on the order of 500^4 entries.
func TestListDirCapsTheWholeResponse(t *testing.T) {
	root := t.TempDir()
	// Three levels of 30 directories each, each holding 30 files.
	for a := range 30 {
		for b := range 30 {
			for c := range 30 {
				dir := filepath.Join(root, fmt.Sprintf("d%d", a), fmt.Sprintf("e%d", b), fmt.Sprintf("f%d", c))
				mustWrite(t, filepath.Join(dir, "x.txt"), "x\n")
			}
		}
	}
	got, err := listDir(root, ".", 3, newBudget())
	if err != nil {
		t.Fatal(err)
	}
	if countEntries(got.Entries) > maxTotalEntries {
		t.Errorf("listing returned %d entries, over the %d budget", countEntries(got.Entries), maxTotalEntries)
	}
	if !got.Truncated {
		t.Error("Truncated = false, but the budget was reached")
	}
}

func countEntries(entries []dirEntry) int {
	n := len(entries)
	for _, e := range entries {
		n += countEntries(e.Children)
	}
	return n
}
