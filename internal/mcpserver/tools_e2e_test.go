package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/config"
	"github.com/arisvia/cyrene-bridge/internal/policy"
	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The end-to-end tests drive the tools through the real HTTP handler with a
// real bearer middleware, because that is the only path that exercises the
// connection identity: a handler called directly would see no TokenInfo and
// would pass the policy check with an empty connection id.

// harness is a running bridge with one registered workspace.
type harness struct {
	srv    *Server
	store  *store.Store
	http   *httptest.Server
	client *mcp.ClientSession
	root   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "proj")
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "src", "main.go"), "package main\n\nfunc main() {}\n")
	mustWrite(t, filepath.Join(root, "README.md"), "# hi\n")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, ".git", "config"), "[core]\n")

	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.AddWorkspace(context.Background(), "proj", root, true); err != nil {
		t.Fatalf("AddWorkspace: %v", err)
	}

	cfg := &config.Config{DataDir: dataDir, Origin: "https://bridge.example", Resource: "https://bridge.example/mcp"}
	srv := New(cfg, st, policy.New(st), "test")

	// A verifier that trusts the token to name the connection, standing in for
	// the OAuth server's lookup. It keeps the identity plumbing under test
	// without dragging the pairing flow into every case.
	verify := func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		if !strings.HasPrefix(token, "tok_") {
			return nil, fmt.Errorf("%w: bad token", auth.ErrInvalidToken)
		}
		// The middleware rejects a zero Expiration unless
		// AllowMissingExpiration is set, so this mirrors what the OAuth
		// server returns: a real expiry alongside the connection id.
		return &auth.TokenInfo{
			Scopes:     []string{"bridge"},
			Expiration: time.Now().Add(time.Hour),
			UserID:     strings.TrimPrefix(token, "tok_"),
		}, nil
	}
	h := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
		Scopes: []string{"bridge"},
	})(srv.Handler())

	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	// The bearer header has to travel on every request, so the transport gets
	// a client that adds it.
	httpClient := &http.Client{Transport: bearerTransport{token: "tok_conn1", base: http.DefaultTransport}}
	session, err := client.Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: ts.URL, HTTPClient: httpClient}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	return &harness{srv: srv, store: st, http: ts, client: session, root: root}
}

// bearerTransport adds the Authorization header to every request.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

// as reconnects with a different connection identity.
func (h *harness) as(t *testing.T, connID string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	httpClient := &http.Client{Transport: bearerTransport{token: "tok_" + connID, base: http.DefaultTransport}}
	session, err := client.Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: h.http.URL, HTTPClient: httpClient}, nil)
	if err != nil {
		t.Fatalf("connect as %s: %v", connID, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func (h *harness) grant(t *testing.T, connID, decision string) {
	t.Helper()
	if _, err := h.store.GrantPermission(context.Background(), connID, "proj", store.PermRead, decision); err != nil {
		t.Fatalf("GrantPermission: %v", err)
	}
}

func call(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", tool, err)
	}
	return res
}

func payload(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("result has no content")
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content block is %T, want *mcp.TextContent", res.Content[0])
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text.Text), &out); err != nil {
		t.Fatalf("result is not JSON: %v (%s)", err, text.Text)
	}
	return out
}

func payloadText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// A connection with no policy row must be refused by every read tool, and the
// refusal must not reveal that the workspace or the file exists.
func TestReadToolsDenyWithoutAGrant(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"list_directory", map[string]any{"project": "proj"}},
		{"read_file", map[string]any{"project": "proj", "path": "README.md"}},
		{"search_files", map[string]any{"project": "proj", "pattern": "main"}},
		{"read_project_files", map[string]any{"project": "proj", "paths": []string{"README.md"}}},
		{"read_image", map[string]any{"project": "proj", "path": "README.md"}},
		{"read_handoff", map[string]any{"project": "proj"}},
	}
	for _, tc := range cases {
		res := call(t, h.client, tc.tool, tc.args)
		if !res.IsError {
			t.Errorf("%s succeeded without a grant", tc.tool)
			continue
		}
		got := payload(t, res)
		if got["status"] != "denied" {
			t.Errorf("%s status = %v, want denied", tc.tool, got["status"])
		}
		msg, _ := got["message"].(string)
		if strings.Contains(msg, "README.md") || strings.Contains(msg, "src") {
			t.Errorf("%s denial leaked a path: %q", tc.tool, msg)
		}
	}
}

// An unknown workspace name must be indistinguishable from a denial: otherwise
// the name space is probeable.
func TestUnknownWorkspaceLooksLikeADenial(t *testing.T) {
	h := newHarness(t)
	res := call(t, h.client, "read_file", map[string]any{"project": "nope", "path": "README.md"})
	if got := payload(t, res); got["status"] != "denied" {
		t.Errorf("status = %v, want denied", got["status"])
	}
}

// A grant to one connection must not reach another.
func TestAGrantIsPerConnection(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	other := h.as(t, "conn2")

	if res := call(t, h.client, "read_file", map[string]any{"project": "proj", "path": "README.md"}); res.IsError {
		t.Errorf("the granted connection was refused: %s", payloadText(res))
	}
	if res := call(t, other, "read_file", map[string]any{"project": "proj", "path": "README.md"}); !res.IsError {
		t.Error("a second connection read a file without its own grant")
	}
}

func TestReadToolsWorkWithAGrant(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)

	t.Run("list_directory", func(t *testing.T) {
		got := payload(t, call(t, h.client, "list_directory", map[string]any{"project": "proj"}))
		if got["path"] != "." {
			t.Errorf("path = %v, want .", got["path"])
		}
		if entries, _ := got["entries"].([]any); len(entries) == 0 {
			t.Fatal("no entries")
		}
	})

	t.Run("read_file", func(t *testing.T) {
		got := payload(t, call(t, h.client, "read_file", map[string]any{"project": "proj", "path": "src/main.go"}))
		if content, _ := got["content"].(string); !strings.Contains(content, "package main") {
			t.Errorf("content = %q", content)
		}
		if got["path"] != "src/main.go" {
			t.Errorf("path = %v, want src/main.go", got["path"])
		}
	})

	t.Run("search_files", func(t *testing.T) {
		got := payload(t, call(t, h.client, "search_files", map[string]any{"project": "proj", "pattern": "func main"}))
		if hits, _ := got["hits"].([]any); len(hits) != 1 {
			t.Errorf("hits = %v, want 1", got["hits"])
		}
	})

	t.Run("read_project_files", func(t *testing.T) {
		got := payload(t, call(t, h.client, "read_project_files",
			map[string]any{"project": "proj", "paths": []string{"README.md", "src/main.go"}}))
		if got["read"] != float64(2) || got["failed"] != float64(0) {
			t.Errorf("read = %v, failed = %v, want 2 and 0", got["read"], got["failed"])
		}
	})

	t.Run("read_handoff_absent", func(t *testing.T) {
		got := payload(t, call(t, h.client, "read_handoff", map[string]any{"project": "proj"}))
		if got["exists"] != false {
			t.Errorf("exists = %v, want false", got["exists"])
		}
		if got["next_step"] == nil {
			t.Error("a missing handoff must explain how to create one")
		}
	})
}

func TestReadHandoffReturnsTheNote(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	mustWrite(t, filepath.Join(h.root, ".agents", "handoff.md"), "## Goal\n\nship M2\n")

	got := payload(t, call(t, h.client, "read_handoff", map[string]any{"project": "proj"}))
	if got["exists"] != true {
		t.Fatalf("exists = %v, want true", got["exists"])
	}
	if content, _ := got["content"].(string); !strings.Contains(content, "ship M2") {
		t.Errorf("content = %q", content)
	}
}

// A granted connection still cannot read outside its workspace.
func TestGrantedConnectionCannotEscapeTheWorkspace(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	outside := filepath.Join(filepath.Dir(h.root), "secret.txt")
	mustWrite(t, outside, "top secret\n")

	for _, path := range []string{"../secret.txt", "src/../../secret.txt", outside} {
		res := call(t, h.client, "read_file", map[string]any{"project": "proj", "path": path})
		if !res.IsError {
			t.Errorf("read_file(%q) succeeded", path)
			continue
		}
		if got := payload(t, res); got["status"] != "outside_workspace" {
			t.Errorf("read_file(%q) status = %v, want outside_workspace", path, got["status"])
		}
		if strings.Contains(payloadText(res), "top secret") {
			t.Errorf("read_file(%q) leaked the file contents", path)
		}
	}
}

// The .git directory is not readable even with a grant.
func TestGrantedConnectionCannotReadGitInternals(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	res := call(t, h.client, "read_file", map[string]any{"project": "proj", "path": ".git/config"})
	if got := payload(t, res); got["status"] != "protected_path" {
		t.Errorf("status = %v, want protected_path", got["status"])
	}
}

// A batch read reports per-file failures without losing the successes.
func TestBatchReadReportsPartialFailures(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	got := payload(t, call(t, h.client, "read_project_files",
		map[string]any{"project": "proj", "paths": []string{"README.md", "nope.txt", ".git/config"}}))
	if got["read"] != float64(1) || got["failed"] != float64(2) {
		t.Errorf("read = %v, failed = %v, want 1 and 2", got["read"], got["failed"])
	}
	for _, f := range got["files"].([]any) {
		m, _ := f.(map[string]any)
		switch m["path"] {
		case "nope.txt":
			if m["error"] == nil {
				t.Error("a missing file must carry an error")
			}
		case "README.md":
			if m["ok"] != true {
				t.Error("the readable file must be marked ok")
			}
		}
	}
}

func TestBatchReadRejectsTooManyPaths(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	paths := make([]string, maxBatchFiles+1)
	for i := range paths {
		paths[i] = "README.md"
	}
	if res := call(t, h.client, "read_project_files", map[string]any{"project": "proj", "paths": paths}); !res.IsError {
		t.Error("a batch over the limit was accepted")
	}
}

func TestSearchRejectsAnInvalidPatternGracefully(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	got := payload(t, call(t, h.client, "search_files", map[string]any{"project": "proj", "pattern": "func("}))
	if got["status"] != "invalid_pattern" {
		t.Errorf("status = %v, want invalid_pattern", got["status"])
	}
	if got["next_step"] == nil {
		t.Error("an invalid pattern must say how to fix it")
	}
}

// read_image returns a text block with the metadata and an image block with
// the bytes; the format comes from the bytes, not the extension.
func TestReadImageReturnsMetadataAndImage(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)

	png := make([]byte, 64)
	copy(png, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	png[16], png[17], png[18], png[19] = 0, 0, 0, 8
	png[20], png[21], png[22], png[23] = 0, 0, 0, 4
	if err := os.WriteFile(filepath.Join(h.root, "pic.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	res := call(t, h.client, "read_image", map[string]any{"project": "proj", "path": "pic.png"})
	if res.IsError {
		t.Fatalf("read_image failed: %s", payloadText(res))
	}
	if len(res.Content) != 2 {
		t.Fatalf("content = %d blocks, want metadata + image", len(res.Content))
	}
	if _, ok := res.Content[1].(*mcp.ImageContent); !ok {
		t.Fatalf("second block is %T, want *mcp.ImageContent", res.Content[1])
	}
	meta := payload(t, res)
	if meta["mime_type"] != "image/png" {
		t.Errorf("mime_type = %v, want image/png", meta["mime_type"])
	}
	if meta["width"] != float64(8) || meta["height"] != float64(4) {
		t.Errorf("dimensions = %vx%v, want 8x4", meta["width"], meta["height"])
	}
}

// A text file named .png must be refused: the extension is not evidence.
func TestReadImageRefusesAFakeExtension(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	mustWrite(t, filepath.Join(h.root, "fake.png"), "this is not an image\n")
	if res := call(t, h.client, "read_image", map[string]any{"project": "proj", "path": "fake.png"}); !res.IsError {
		t.Error("a text file named .png was returned as an image")
	}
}

// A revoked grant takes effect immediately.
func TestRevokingAGrantStopsAccess(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	if res := call(t, h.client, "read_file", map[string]any{"project": "proj", "path": "README.md"}); res.IsError {
		t.Fatalf("the granted connection was refused: %s", payloadText(res))
	}
	if err := h.store.RevokePolicy(context.Background(), "conn1", "proj"); err != nil {
		t.Fatal(err)
	}
	if res := call(t, h.client, "read_file", map[string]any{"project": "proj", "path": "README.md"}); !res.IsError {
		t.Error("a revoked connection could still read")
	}
}

// Every tool must carry a complete annotation set, because the platform
// treats a missing annotation as most dangerous.
func TestEveryToolIsAnnotated(t *testing.T) {
	h := newHarness(t)
	res, err := h.client.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		// M1/M2
		"workspace_status", "list_directory", "search_files", "read_file",
		"read_project_files", "read_image", "read_handoff",
		// M3
		"write_file", "write_project_files", "apply_patch",
		"delete_file", "list_trash", "restore_file",
		"git_status", "git_diff", "git_log", "git_exec",
		"approval_status",
		// M4
		"run_command", "run_task", "command_status", "stop_command",
		// M5
		"write_handoff",
	}
	// The tools that change something, and the ones that do not.
	// approval_status is in the first group because a request the owner
	// approved after its turn timed out is carried out by that call.
	mutating := map[string]bool{
		"write_file": true, "write_project_files": true, "apply_patch": true,
		"delete_file": true, "restore_file": true, "git_exec": true,
		"approval_status": true, "write_handoff": true,
		"run_command": true, "run_task": true, "stop_command": true,
	}
	// A command can delete things and reach the network, so both command
	// tools are destructive and open-world; stop_command ends a process tree,
	// which is destructive but reaches nothing outside this machine.
	destructive := map[string]bool{
		"delete_file": true, "git_exec": true,
		"run_command": true, "run_task": true, "stop_command": true,
	}
	openWorld := map[string]bool{
		"git_exec": true, "run_command": true, "run_task": true,
	}

	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = true
		if tool.Description == "" {
			t.Errorf("%s has no description", tool.Name)
		}
		a := tool.Annotations
		if a == nil {
			t.Errorf("%s has no annotations", tool.Name)
			continue
		}
		// Every field is written out explicitly: the platform treats a
		// missing annotation as most dangerous (docs/TOOLS.md §1).
		if a.DestructiveHint == nil {
			t.Errorf("%s DestructiveHint is not set", tool.Name)
		}
		if a.OpenWorldHint == nil {
			t.Errorf("%s OpenWorldHint is not set", tool.Name)
		}
		if a.ReadOnlyHint == mutating[tool.Name] {
			t.Errorf("%s ReadOnlyHint = %v, want %v", tool.Name, a.ReadOnlyHint, !mutating[tool.Name])
		}
		if a.DestructiveHint != nil && *a.DestructiveHint != destructive[tool.Name] {
			t.Errorf("%s DestructiveHint = %v, want %v", tool.Name, *a.DestructiveHint, destructive[tool.Name])
		}
		if a.OpenWorldHint != nil && *a.OpenWorldHint != openWorld[tool.Name] {
			t.Errorf("%s OpenWorldHint = %v, want %v", tool.Name, *a.OpenWorldHint, openWorld[tool.Name])
		}
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("tool %s is not registered", name)
		}
	}
}

// A tool must not expose an outputSchema: the platform ignores
// structuredContent, so a generated schema only misleads it.
func TestToolsHaveNoOutputSchema(t *testing.T) {
	h := newHarness(t)
	res, err := h.client.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.OutputSchema != nil {
			t.Errorf("%s exposes an outputSchema", tool.Name)
		}
	}
}

// The input schema must describe each parameter, because that is all the model
// has to go on when it fills in arguments.
func TestToolSchemasDescribeTheirArguments(t *testing.T) {
	h := newHarness(t)
	res, err := h.client.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name == "workspace_status" {
			continue // takes no arguments
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s: schema is not an object: %v", tool.Name, err)
		}
		props, _ := schema["properties"].(map[string]any)
		if len(props) == 0 {
			t.Errorf("%s has no input properties", tool.Name)
			continue
		}
		for name, v := range props {
			p, _ := v.(map[string]any)
			if d, _ := p["description"].(string); d == "" {
				t.Errorf("%s: parameter %q has no description", tool.Name, name)
			}
		}
	}
}

// A tool call must complete well inside the 45 second foreground budget.
func TestReadToolsAreFast(t *testing.T) {
	h := newHarness(t)
	h.grant(t, "conn1", store.DecisionAllow)
	start := time.Now()
	call(t, h.client, "list_directory", map[string]any{"project": "proj"})
	call(t, h.client, "read_file", map[string]any{"project": "proj", "path": "README.md"})
	call(t, h.client, "search_files", map[string]any{"project": "proj", "pattern": "main"})
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("three read calls took %v; the foreground budget is 45s", elapsed)
	}
}
