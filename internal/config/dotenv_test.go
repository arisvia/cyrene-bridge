package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRuntimeEnvMissingFile(t *testing.T) {
	rt, err := LoadRuntimeEnv(filepath.Join(t.TempDir(), ".env"))
	if err != nil {
		t.Fatalf("LoadRuntimeEnv missing: %v", err)
	}
	if rt.SourceFile != "" || len(rt.Vars) != 0 || len(rt.PathAppend) != 0 || len(rt.PathPrepend) != 0 {
		t.Fatalf("expected empty RuntimeEnv, got %+v", rt)
	}
}

func TestLoadRuntimeEnvParsesVarsAndPath(t *testing.T) {
	sep := string(os.PathListSeparator)
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	content := "\uFEFF# Runtime toolchain env\n" +
		"PATH_PREPEND=C:\\Tools\\bin\n" +
		"PATH_APPEND=\"C:\\Android\\platform-tools\"" + sep + "C:\\Users\\Miku\\go\\bin\n" +
		"PATH=C:\\Before" + sep + "${PATH}" + sep + "C:\\After\n" +
		"ANDROID_HOME=C:\\Android\\Sdk # inline comment\n" +
		"ANDROID_USER_HOME=\"C:\\Users\\Miku\\.android\"\n" +
		"export HTTP_PROXY='http://127.0.0.1:7890'\n"
	if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	rt, err := LoadRuntimeEnv(envFile)
	if err != nil {
		t.Fatalf("LoadRuntimeEnv: %v", err)
	}
	if rt.SourceFile != envFile {
		t.Fatalf("SourceFile = %q, want %q", rt.SourceFile, envFile)
	}
	if got := rt.Vars["ANDROID_HOME"]; got != `C:\Android\Sdk` {
		t.Fatalf("ANDROID_HOME = %q", got)
	}
	if got := rt.Vars["ANDROID_USER_HOME"]; got != `C:\Users\Miku\.android` {
		t.Fatalf("ANDROID_USER_HOME = %q", got)
	}
	if got := rt.Vars["HTTP_PROXY"]; got != "http://127.0.0.1:7890" {
		t.Fatalf("HTTP_PROXY = %q", got)
	}
	if _, hasPath := rt.Vars["PATH"]; hasPath {
		t.Fatalf("PATH should not be stored in Vars")
	}

	merged := MergePath(`C:\Windows\System32`, rt.PathPrepend, rt.PathAppend)
	parts := strings.Split(merged, sep)
	wantOrder := []string{
		`C:\Tools\bin`,
		`C:\Before`,
		`C:\Windows\System32`,
		`C:\Android\platform-tools`,
		`C:\Users\Miku\go\bin`,
		`C:\After`,
	}
	if len(parts) != len(wantOrder) {
		t.Fatalf("merged parts = %v, want %v", parts, wantOrder)
	}
	for i := range wantOrder {
		if parts[i] != wantOrder[i] {
			t.Fatalf("parts[%d] = %q, want %q", i, parts[i], wantOrder[i])
		}
	}
}

func TestLoadRuntimeEnvDirectPathAppendsSafely(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	if err := os.WriteFile(envFile, []byte("PATH=C:\\Custom\\bin\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rt, err := LoadRuntimeEnv(envFile)
	if err != nil {
		t.Fatalf("LoadRuntimeEnv: %v", err)
	}
	merged := MergePath(`C:\Windows\System32`, rt.PathPrepend, rt.PathAppend)
	if !strings.Contains(merged, `C:\Windows\System32`) || !strings.Contains(merged, `C:\Custom\bin`) {
		t.Fatalf("expected both system and custom path, got %q", merged)
	}
}
