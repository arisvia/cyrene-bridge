//go:build windows

package util

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestBuildIcaclsArgsRegularUserDir(t *testing.T) {
	got := buildIcaclsArgs(`C:\data`, "*S-1-5-21-1000", true)
	want := []string{
		`C:\data`, "/inheritance:d",
		"/remove:g", "*S-1-5-32-545",
		"/remove:g", "*S-1-5-11",
		"/remove:g", "*S-1-1-0",
		"/grant:r", "*S-1-5-21-1000:(OI)(CI)(F)",
		"/grant:r", "*S-1-5-18:(OI)(CI)(F)",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildIcaclsArgs() = %v, want %v", got, want)
	}
}

func TestBuildIcaclsArgsSystemFile(t *testing.T) {
	got := buildIcaclsArgs(`C:\data\panel.password`, "*S-1-5-18", false)
	want := []string{
		`C:\data\panel.password`, "/inheritance:d",
		"/remove:g", "*S-1-5-32-545",
		"/remove:g", "*S-1-5-11",
		"/remove:g", "*S-1-1-0",
		"/grant:r", "*S-1-5-18:(F)",
		"/grant:r", "*S-1-5-32-544:(F)",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildIcaclsArgs() = %v, want %v", got, want)
	}
}

func TestRestrictToCurrentUser(t *testing.T) {
	dir := t.TempDir()
	if err := RestrictToCurrentUser(dir); err != nil {
		t.Fatalf("RestrictToCurrentUser(dir): %v", err)
	}
	if err := RestrictToCurrentUser(dir); err != nil {
		t.Fatalf("RestrictToCurrentUser(dir) second call: %v", err)
	}
	f := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(f, []byte("ok"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := RestrictToCurrentUser(f); err != nil {
		t.Fatalf("RestrictToCurrentUser(file): %v", err)
	}
	if err := RestrictToCurrentUser(f); err != nil {
		t.Fatalf("RestrictToCurrentUser(file) second call: %v", err)
	}
}
