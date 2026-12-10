//go:build !windows

package mcpserver

import "os"

// openSharedForRead opens a file for reading.
//
// On POSIX a reader never prevents a file from being replaced, so this is
// plain os.Open. The Windows build has to ask for delete sharing explicitly,
// because a file cannot be replaced while any handle denies it.
func openSharedForRead(path string) (*os.File, error) { return os.Open(path) }

// replaceFile moves src over dst.
func replaceFile(src, dst string) error { return os.Rename(src, dst) }
