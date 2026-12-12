package mcpserver

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/util"
)

// A job's output is unbounded, and the model does not read it until it asks.
// It cannot be kept in memory, and it cannot be left to grow on disk either: a
// build that prints a gigabyte would fill the disk the bridge's own database
// lives on.
//
// The command writes to the file handle directly rather than through a pipe,
// because a pipe would make the wait depend on every process that inherited
// it (see internal/proc Options). That rules out intercepting writes to
// compact them, so the bound is enforced in two places instead:
//
//   - while the command runs, a size check ends a job whose output has passed
//     the hard ceiling. A command printing that much is not producing output a
//     model can use, and killing it is reported as such.
//   - once it has ended, the file is cut down to the ring size. The cut is
//     written to a temporary file and renamed over the original, so a reader
//     sees either the whole old file or the whole new one, never a torn tail.

// ringLog is one stream of a job's output.
type ringLog struct {
	mu    sync.Mutex
	path  string
	f     *os.File
	limit int64
	// dropped counts what the final cut discarded, so a reader can be told the
	// log is partial rather than reading a truncated tail as the whole output.
	dropped int64
	closed  bool
}

// openRingLog creates path, truncating anything already there.
func openRingLog(path string, limit int64) (*ringLog, error) {
	if limit <= 0 {
		limit = 64 << 10
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// The mode is advisory on Windows; util.RestrictToCurrentUser below is what
	// actually narrows the ACL, the same way the database and the panel
	// secrets are narrowed.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := util.RestrictToCurrentUser(path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &ringLog{path: path, f: f, limit: limit}, nil
}

// File returns the handle the command writes to. The command owns its own
// offset; nothing here seeks it.
func (r *ringLog) File() *os.File { return r.f }

// Size reports how many bytes the command has written.
func (r *ringLog) Size() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return 0
	}
	info, err := r.f.Stat()
	if err != nil {
		return 0
	}
	return info.Size()
}

// Close releases the handle. It is safe to call twice.
func (r *ringLog) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	return r.f.Close()
}

// Finalize cuts the file down to the ring size, once the command has ended.
//
// The cut is written to a temporary file and renamed over the original, so a
// reader that is reading the tail at this moment sees one whole version or the
// other. Truncating and rewriting in place would let it read a file that is
// half old and half new.
func (r *ringLog) Finalize() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	info, err := r.f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size <= r.limit {
		// Nothing to cut, but the handle is still released: the command has
		// ended, and a log left open keeps the file locked on Windows, which
		// is what made the cleanup of a finished job's log fail.
		r.closed = true
		return r.f.Close()
	}
	if _, err := r.f.Seek(size-r.limit, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, r.limit)
	n, err := io.ReadFull(r.f, buf)
	if err != nil && n == 0 {
		return err
	}
	tmp := r.path + ".cut"
	if err := os.WriteFile(tmp, buf[:n], 0o600); err != nil {
		return err
	}
	if err := util.RestrictToCurrentUser(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// The command has ended by the time this runs, so the write handle is no
	// longer needed. It has to be closed before the file is replaced: on
	// Windows a file cannot be replaced while any handle to it is open
	// without delete sharing, and this one was not opened with it. Measured:
	// with the handle open, both Rename and Remove fail, and the cut silently
	// does not happen — leaving the log unbounded on disk.
	r.closed = true
	if err := r.f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := replaceFile(tmp, r.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	r.dropped += size - int64(n)
	return nil
}

// Dropped reports how many bytes the final cut discarded.
func (r *ringLog) Dropped() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// readTail returns the last n bytes of a file and the file's size.
//
// A file that is shorter than n is returned whole, so a caller never has to
// know how much there is before asking for a tail.
func readTail(path string, n int64) (string, int64, error) {
	// Opened with delete sharing, so a reader cannot make the final cut fail.
	f, err := openSharedForRead(path)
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

// CleanRunLogs removes a finished job's logs once they are past the retention
// window, and returns how many files it removed.
//
// It is exported because the bridge's cleanup loop owns the schedule; the
// mcpserver layer owns the files.
func CleanRunLogs(dataDir string) (int, error) {
	return cleanRunDir(dataDir, runLogMaxAgeDays)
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
