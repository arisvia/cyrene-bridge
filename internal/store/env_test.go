package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestValidateEnvKey(t *testing.T) {
	valid := []string{"GH_TOKEN", "GITHUB_TOKEN", "API_KEY_2", "_PRIVATE"}
	for _, k := range valid {
		if err := ValidateEnvKey(k); err != nil {
			t.Errorf("ValidateEnvKey(%q) unexpected error: %v", k, err)
		}
	}
	invalid := []string{
		"", "1ABC", "BAD-KEY", "A B",
		"PATH", "path", "COMSPEC", "LD_PRELOAD", "NODE_OPTIONS",
		"GOFLAGS", "GIT_SSH_COMMAND", "GIT_CONFIG_KEY_0", "CYRENE_BRIDGE_TOKEN",
	}
	for _, k := range invalid {
		if err := ValidateEnvKey(k); err == nil {
			t.Errorf("ValidateEnvKey(%q) expected error, got nil", k)
		}
	}
}

func TestMaskSecretAndRedactText(t *testing.T) {
	if got := MaskSecret(""); got != "" {
		t.Errorf("MaskSecret empty = %q", got)
	}
	if got := MaskSecret("short"); got != "••••••••" {
		t.Errorf("MaskSecret short = %q", got)
	}
	if got := MaskSecret("ghp_1234567890abcd"); got != "ghp_••••abcd" {
		t.Errorf("MaskSecret token = %q", got)
	}

	out := RedactText("token=ghp_supersecret1234 and ghp_supersecret", []string{"ghp_supersecret1234", "ghp_supersecret"})
	if out != "token=[REDACTED] and [REDACTED]" {
		t.Errorf("RedactText = %q", out)
	}
}

func TestEnvVarCRUDAndResolve(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	wsDir := filepath.Join(t.TempDir(), "proj")
	if err := s.AddWorkspace(ctx, "proj", wsDir, true); err != nil {
		t.Fatalf("AddWorkspace: %v", err)
	}

	if _, err := s.SetEnvVar(ctx, "", "GH_TOKEN", "ghp_global_secret_1111"); err != nil {
		t.Fatalf("SetEnvVar global: %v", err)
	}
	if _, err := s.SetEnvVar(ctx, "", "OPENAI_BASE", "https://api.example.com"); err != nil {
		t.Fatalf("SetEnvVar global 2: %v", err)
	}
	if _, err := s.SetEnvVar(ctx, "proj", "GH_TOKEN", "ghp_proj_secret_9999"); err != nil {
		t.Fatalf("SetEnvVar proj: %v", err)
	}
	if _, err := s.SetEnvVar(ctx, "missing", "FOO", "bar"); err == nil {
		t.Fatalf("expected error for unknown workspace scope")
	}

	listed, err := s.ListEnvVars(ctx)
	if err != nil {
		t.Fatalf("ListEnvVars: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("ListEnvVars len = %d, want 3", len(listed))
	}
	for _, item := range listed {
		if item.Key == "GH_TOKEN" && item.Scope == "" && item.Masked != "ghp_••••1111" {
			t.Errorf("unexpected masked global GH_TOKEN: %q", item.Masked)
		}
	}

	resolved, err := s.ResolveEnvVars(ctx, "proj")
	if err != nil {
		t.Fatalf("ResolveEnvVars: %v", err)
	}
	if len(resolved) != 2 {
		t.Fatalf("ResolveEnvVars len = %d, want 2", len(resolved))
	}
	got := map[string]string{}
	for _, ev := range resolved {
		got[ev.Key] = ev.Value
	}
	if got["GH_TOKEN"] != "ghp_proj_secret_9999" {
		t.Errorf("workspace override failed: got %q", got["GH_TOKEN"])
	}
	if got["OPENAI_BASE"] != "https://api.example.com" {
		t.Errorf("global fallback failed: got %q", got["OPENAI_BASE"])
	}

	if err := s.DeleteEnvVar(ctx, "proj", "GH_TOKEN"); err != nil {
		t.Fatalf("DeleteEnvVar: %v", err)
	}
	if err := s.DeleteEnvVar(ctx, "proj", "GH_TOKEN"); err != ErrNotFound {
		t.Fatalf("second DeleteEnvVar = %v, want ErrNotFound", err)
	}
}
