package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// timeAgo returns a moment n days in the past, for dating a log file.
func timeAgo(days int) time.Time {
	return time.Now().Add(-time.Duration(days) * 24 * time.Hour)
}

// The correctness review's E-3: the final cut must succeed while a reader
// holds the log open.
//
// On Windows a file cannot be replaced while any handle to it is open without
// delete sharing. The log's own write handle was one, and a reader opened with
// plain os.Open was another, so the cut failed with "Access is denied" — and
// the error was discarded, leaving the log unbounded on disk while reporting
// that nothing had been dropped.
func TestTheRingCutSucceedsWithAReaderOpen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job.out")
	const limit = 1024

	r, err := openRingLog(path, limit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.File().WriteString(strings.Repeat("x", 4*limit)); err != nil {
		t.Fatal(err)
	}

	// A reader holds the log open, as command_status or the panel's log view
	// would at this moment.
	hold, err := openSharedForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()

	if err := r.Finalize(); err != nil {
		t.Fatalf("Finalize failed with a reader open: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > limit {
		t.Errorf("the log is %d bytes after the cut, want at most %d", info.Size(), limit)
	}
	if r.Dropped() == 0 {
		t.Error("the cut did not record what it dropped, so a reader would be told the log is complete")
	}
}

func TestTheRingCutKeepsTheTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job.out")
	const limit = 64

	r, err := openRingLog(path, limit)
	if err != nil {
		t.Fatal(err)
	}
	// The last limit bytes are what a reader must still see.
	if _, err := r.File().WriteString(strings.Repeat("a", limit) + "THE-TAIL"); err != nil {
		t.Fatal(err)
	}
	if err := r.Finalize(); err != nil {
		t.Fatal(err)
	}
	tail, size, err := readTail(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(tail, "THE-TAIL") {
		t.Errorf("the cut kept %q, want it to end with THE-TAIL", tail)
	}
	if size > limit {
		t.Errorf("the log is %d bytes, want at most %d", size, limit)
	}
}

func TestTheRingCutLeavesASmallLogAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job.out")
	r, err := openRingLog(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.File().WriteString("small"); err != nil {
		t.Fatal(err)
	}
	if err := r.Finalize(); err != nil {
		t.Fatal(err)
	}
	if r.Dropped() != 0 {
		t.Errorf("dropped = %d, want 0 for a log under the limit", r.Dropped())
	}
	tail, _, err := readTail(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tail != "small" {
		t.Errorf("the log reads %q, want it untouched", tail)
	}
}

func TestFinalizeIsSafeToCallTwice(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job.out")
	r, err := openRingLog(path, 64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.File().WriteString(strings.Repeat("x", 256)); err != nil {
		t.Fatal(err)
	}
	if err := r.Finalize(); err != nil {
		t.Fatal(err)
	}
	if err := r.Finalize(); err != nil {
		t.Errorf("a second Finalize failed: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("Close after Finalize failed: %v", err)
	}
}

func TestReadTailOnAMissingFile(t *testing.T) {
	tail, size, err := readTail(filepath.Join(t.TempDir(), "absent"), 100)
	if err != nil {
		t.Fatalf("a missing log was an error: %v", err)
	}
	if tail != "" || size != 0 {
		t.Errorf("readTail = (%q, %d), want empty", tail, size)
	}
}

func TestReadTailBounds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0123456789"},  // 0 reads the whole file
		{-1, "0123456789"}, // a negative tail also reads the whole file
		{4, "6789"},
		{100, "0123456789"}, // more than there is
	}
	for _, tc := range cases {
		got, size, err := readTail(path, tc.n)
		if err != nil {
			t.Errorf("readTail(%d): %v", tc.n, err)
			continue
		}
		if got != tc.want {
			t.Errorf("readTail(%d) = %q, want %q", tc.n, got, tc.want)
		}
		if size != 10 {
			t.Errorf("readTail(%d) size = %d, want 10", tc.n, size)
		}
	}
}

func TestCleanRunDirRemovesOldLogs(t *testing.T) {
	dataDir := t.TempDir()
	runDir := filepath.Join(dataDir, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(runDir, "fresh.out")
	old := filepath.Join(runDir, "old.out")
	for _, p := range []string{fresh, old} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A file dated well past the retention window.
	if err := os.Chtimes(old, timeAgo(runLogMaxAgeDays+1), timeAgo(runLogMaxAgeDays+1)); err != nil {
		t.Fatal(err)
	}
	n, err := cleanRunDir(dataDir, runLogMaxAgeDays)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("removed %d files, want 1", n)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the old log was not removed")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a fresh log was removed")
	}
}

func TestCleanRunDirOnAMissingDirectory(t *testing.T) {
	n, err := cleanRunDir(t.TempDir(), 7)
	if err != nil {
		t.Fatalf("a missing run directory was an error: %v", err)
	}
	if n != 0 {
		t.Errorf("removed %d files from a directory that does not exist", n)
	}
}
