//go:build windows

package mcpserver

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// openSharedForRead opens a file for reading while allowing another handle to
// delete it.
//
// Go's os.Open asks for a share mode that permits reading and writing but not
// deletion. That matters for the ring log: on Windows a file cannot be
// replaced while any handle denies delete access, so a reader holding the log
// open would make the final cut fail and leave the log unbounded on disk —
// measured: "Access is denied" for Rename, and "being used by another
// process" for Remove, with a plain os.Open reader present.
func openSharedForRead(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		// A missing file is reported the way os.Open would, so callers can
		// treat "no log yet" the same on both platforms.
		if err == windows.ERROR_FILE_NOT_FOUND || err == windows.ERROR_PATH_NOT_FOUND {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// replaceFile moves src over dst, closing the caller's own handle to dst
// first if it is still open.
//
// On Windows a file cannot be replaced while any handle to it is open without
// FILE_SHARE_DELETE, and ringLog's own write handle is one. Closing it here is
// what makes the cut possible; readers opened through openSharedForRead do not
// block it.
func replaceFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// The rename failed because something holds dst. Removing it and trying
	// again works when every handle permits deletion, which is what a reader
	// opened through openSharedForRead does.
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("the old log could not be replaced: %w", err)
	}
	return os.Rename(src, dst)
}
