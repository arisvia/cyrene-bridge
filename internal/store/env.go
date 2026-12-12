package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// EnvVar is a user-configured environment variable stored in SQLite.
// Scope "" applies globally to all workspaces; a non-empty scope matches a
// specific workspace ID and overrides any global variable with the same key.
type EnvVar struct {
	Scope     string `json:"scope"`
	Key       string `json:"key"`
	Value     string `json:"-"`
	UpdatedAt int64  `json:"updated_at"`
}

// MaskedEnvVar is the safe panel representation of an EnvVar. Raw values are
// never returned by any HTTP or MCP endpoint.
type MaskedEnvVar struct {
	Scope     string `json:"scope"`
	Key       string `json:"key"`
	Masked    string `json:"masked"`
	UpdatedAt int64  `json:"updated_at"`
}

const (
	maxEnvValueBytes = 16 << 10
	minRedactLen     = 4
)

var envKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// blockedEnvKeys are environment variables that alter executable lookup,
// dynamic linking, shell startup, or git hook/helper execution. Refusing them
// ensures user-defined tokens cannot accidentally weaken command isolation.
var blockedEnvKeys = map[string]struct{}{
	"PATH":                               {},
	"PATHEXT":                            {},
	"COMSPEC":                            {},
	"SYSTEMROOT":                         {},
	"WINDIR":                             {},
	"SYSTEMDRIVE":                        {},
	"NODEFAULTCURRENTDIRECTORYINEXEPATH": {},
	"LD_PRELOAD":                         {},
	"LD_LIBRARY_PATH":                    {},
	"LD_AUDIT":                           {},
	"DYLD_INSERT_LIBRARIES":              {},
	"DYLD_LIBRARY_PATH":                  {},
	"DYLD_FRAMEWORK_PATH":                {},
	"IFS":                                {},
	"BASH_ENV":                           {},
	"ENV":                                {},
	"PROMPT_COMMAND":                     {},
	"SHELLOPTS":                          {},
	"PS4":                                {},
	"NODE_OPTIONS":                       {},
	"PYTHONSTARTUP":                      {},
	"PYTHONPATH":                         {},
	"RUBYOPT":                            {},
	"PERL5OPT":                           {},
	"GOFLAGS":                            {},
	"GOROOT":                             {},
	"GIT_SSH":                            {},
	"GIT_SSH_COMMAND":                    {},
	"GIT_ASKPASS":                        {},
	"SSH_ASKPASS":                        {},
	"GIT_EDITOR":                         {},
	"GIT_PAGER":                          {},
	"GIT_EXEC_PATH":                      {},
	"GIT_TEMPLATE_DIR":                   {},
	"GIT_CONFIG":                         {},
	"GIT_CONFIG_GLOBAL":                  {},
	"GIT_CONFIG_SYSTEM":                  {},
	"GIT_CONFIG_PARAMETERS":              {},
	"GIT_CONFIG_COUNT":                   {},
}

var blockedEnvPrefixes = []string{
	"GIT_CONFIG_KEY_",
	"GIT_CONFIG_VALUE_",
	"CYRENE_BRIDGE_",
}

// ValidateEnvKey verifies that key is a valid POSIX/Windows identifier and not
// on the security blocklist.
func ValidateEnvKey(key string) error {
	key = strings.TrimSpace(key)
	if !envKeyRE.MatchString(key) {
		return errors.New("key must match ^[A-Za-z_][A-Za-z0-9_]{0,127}$")
	}
	upper := strings.ToUpper(key)
	if _, blocked := blockedEnvKeys[upper]; blocked {
		return fmt.Errorf("key %q is reserved and cannot be overridden", key)
	}
	for _, prefix := range blockedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("key %q uses a reserved prefix", key)
		}
	}
	return nil
}

// ValidateEnvValue checks value bounds and NUL bytes.
func ValidateEnvValue(val string) error {
	if len(val) > maxEnvValueBytes {
		return fmt.Errorf("value exceeds %d bytes", maxEnvValueBytes)
	}
	if strings.ContainsRune(val, 0) {
		return errors.New("value cannot contain NUL bytes")
	}
	return nil
}

// MaskSecret returns a masked preview of a secret value for UI display.
func MaskSecret(val string) string {
	if val == "" {
		return ""
	}
	r := []rune(val)
	if len(r) <= 8 {
		return "••••••••"
	}
	return string(r[:4]) + "••••" + string(r[len(r)-4:])
}

// ListEnvVars returns all stored environment variables with masked values.
func (s *Store) ListEnvVars(ctx context.Context) ([]MaskedEnvVar, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT scope, key, value, updated_at FROM env_vars ORDER BY scope ASC, key ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MaskedEnvVar
	for rows.Next() {
		var scope, key, val string
		var updatedAt int64
		if err := rows.Scan(&scope, &key, &val, &updatedAt); err != nil {
			return nil, err
		}
		out = append(out, MaskedEnvVar{
			Scope:     scope,
			Key:       key,
			Masked:    MaskSecret(val),
			UpdatedAt: updatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// SetEnvVar validates and upserts an environment variable.
func (s *Store) SetEnvVar(ctx context.Context, scope, key, value string) (MaskedEnvVar, error) {
	scope = strings.TrimSpace(scope)
	key = strings.TrimSpace(key)
	if err := ValidateEnvKey(key); err != nil {
		return MaskedEnvVar{}, err
	}
	if err := ValidateEnvValue(value); err != nil {
		return MaskedEnvVar{}, err
	}
	if scope != "" {
		if _, err := s.GetWorkspace(ctx, scope); err != nil {
			return MaskedEnvVar{}, fmt.Errorf("unknown workspace %q", scope)
		}
	}
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO env_vars (scope, key, value, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(scope, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		scope, key, value, now)
	if err != nil {
		return MaskedEnvVar{}, err
	}
	return MaskedEnvVar{
		Scope:     scope,
		Key:       key,
		Masked:    MaskSecret(value),
		UpdatedAt: now,
	}, nil
}

// DeleteEnvVar removes a stored environment variable.
func (s *Store) DeleteEnvVar(ctx context.Context, scope, key string) error {
	scope = strings.TrimSpace(scope)
	key = strings.TrimSpace(key)
	res, err := s.db.ExecContext(ctx, `DELETE FROM env_vars WHERE scope = ? AND key = ?`, scope, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ResolveEnvVars returns the effective environment variables for workspaceID
// (global variables merged with workspace-specific overrides).
func (s *Store) ResolveEnvVars(ctx context.Context, workspaceID string) ([]EnvVar, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT scope, key, value, updated_at FROM env_vars
		 WHERE scope = '' OR scope = ?
		 ORDER BY CASE WHEN scope = '' THEN 0 ELSE 1 END, key ASC`,
		strings.TrimSpace(workspaceID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byKey := map[string]EnvVar{}
	for rows.Next() {
		var ev EnvVar
		if err := rows.Scan(&ev.Scope, &ev.Key, &ev.Value, &ev.UpdatedAt); err != nil {
			return nil, err
		}
		// Workspace-scoped rows come after global rows and overwrite them.
		byKey[ev.Key] = ev
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]EnvVar, 0, len(byKey))
	for _, ev := range byKey {
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// AllSecretValues returns all distinct non-empty stored env values of length >=
// minRedactLen, sorted longest-first for reliable redaction.
func (s *Store) AllSecretValues(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT value FROM env_vars`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var vals []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		if len(v) >= minRedactLen {
			vals = append(vals, v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	return vals, nil
}

// RedactText replaces every occurrence of any secret in text with [REDACTED].
func RedactText(text string, secrets []string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	for _, sec := range secrets {
		if len(sec) < minRedactLen {
			continue
		}
		if strings.Contains(text, sec) {
			text = strings.ReplaceAll(text, sec, "[REDACTED]")
		}
	}
	return text
}
