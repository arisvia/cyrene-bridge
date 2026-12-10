package mcpserver

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ringFile is an append-only file that keeps only the last limit bytes.
//
// A command's output is unbounded and the model does not read it until it asks,
// so the log cannot be kept in memory and cannot be left to grow on disk
// either: a build that prints a gigabyte would otherwise fill the disk the
// bridge's own database lives on. Compaction rewrites the file from its tail,
// which is amortised O(1) per byte because it only runs once the file is twice
// the limit.
type ringFile struct {
	mu    sync.Mutex
	path  string
	f     *os.File
	size  int64
	limit int64
	// dropped counts what compaction threw away, so a reader can be told the
	// log is partial rather than reading a truncated tail as the whole output.
	dropped int64
	closed  bool
}

// openRingFile creates path, truncating anything already there.
func openRingFile(path string, limit int64) (*ringFile, error) {
	if limit <= 0 {
		limit = 64 << 10
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &ringFile{path: path, f: f, limit: limit}, nil
}

func (r *ringFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		// A command that keeps writing after its log was closed is not an
		// error: the process is being torn down and its output no longer
		// matters. Reporting an error here would make the tree's wait fail.
		return len(p), nil
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	if err != nil {
		return n, err
	}
	if r.size > 2*r.limit {
		r.compactLocked()
	}
	return n, nil
}

// compactLocked keeps the last limit bytes and discards the rest.
func (r *ringFile) compactLocked() {
	keep := r.limit
	if r.size <= keep {
		return
	}
	if _, err := r.f.Seek(r.size-keep, io.SeekStart); err != nil {
		return
	}
	buf := make([]byte, keep)
	n, err := io.ReadFull(r.f, buf)
	if err != nil && n == 0 {
		return
	}
	if err := r.f.Truncate(0); err != nil {
		return
	}
	if _, err := r.f.Seek(0, io.SeekStart); err != nil {
		return
	}
	if _, err := r.f.Write(buf[:n]); err != nil {
		return
	}
	r.dropped += r.size - int64(n)
	r.size = int64(n)
}

// Close releases the file. It is safe to call twice and while a command is
// still writing.
func (r *ringFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	return r.f.Close()
}

// Dropped reports how many bytes compaction discarded.
func (r *ringFile) Dropped() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// readTail returns the last n bytes of a file and the file's size.
//
// A file that is shorter than n is returned whole, so a caller never has to
// know how much there is before asking for a tail.
func readTail(path string, n int64) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", 0, nil
		}
		return "", 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	size := info.Size()
	if n <= 0 || n > size {
		n = size
	}
	if n == 0 {
		return "", size, nil
	}
	if _, err := f.Seek(size-n, io.SeekStart); err != nil {
		return "", size, err
	}
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && read == 0 {
		return "", size, err
	}
	return string(buf[:read]), size, nil
}

// runLogPaths returns the two log paths for a job. stdout and stderr are kept
// apart so the model is not shown an interleaving it cannot parse, and so a
// warning on stderr is not mistaken for the command's result.
func runLogPaths(dataDir, jobID string) (stdout, stderr string) {
	dir := filepath.Join(dataDir, "run")
	return filepath.Join(dir, jobID+".out"), filepath.Join(dir, jobID+".err")
}

// removeRunLogs deletes a job's logs. A missing file is not an error.
func removeRunLogs(dataDir, jobID string) {
	stdout, stderr := runLogPaths(dataDir, jobID)
	for _, p := range []string{stdout, stderr} {
		_ = os.Remove(p)
	}
}

// cleanRunDir removes log files older than maxAgeDays, so a workspace that ran
// thousands of commands does not leave thousands of files behind.
//
// The store's own cleanup deletes the rows; this deletes what the rows pointed
// at. It is deliberately independent of the database: a log file whose row is
// already gone is exactly the kind of leftover that would otherwise never be
// collected.
func cleanRunDir(dataDir string, maxAgeDays int) (int, error) {
	dir := filepath.Join(dataDir, "run")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	cutoff := time.Now().Add(-time.Duration(maxAgeDays) * 24 * time.Hour)
	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
				removed++
			}
		}
	}
	return removed, nil
}
