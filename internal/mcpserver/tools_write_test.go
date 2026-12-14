package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// recordingPublisher collects the events the tool layer sends to the panel.
type recordingPublisher struct {
	mu     sync.Mutex
	events []struct {
		Type    string
		Payload map[string]any
	}
}

func (r *recordingPublisher) Publish(eventType string, payload any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, _ := payload.(map[string]any)
	r.events = append(r.events, struct {
		Type    string
		Payload map[string]any
	}{eventType, m})
}

func (r *recordingPublisher) count(typ string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.events {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// newWriteHarness builds a bridge with a workspace and a write grant.
func newWriteHarness(t *testing.T) (*harness, *recordingPublisher) {
	t.Helper()
	h := newHarness(t)
	pub := &recordingPublisher{}
	h.srv.SetPublisher(pub)
	return h, pub
}

func grantPerm(t *testing.T, h *harness, conn, perm, decision string) {
	t.Helper()
	if _, err := h.store.GrantPermission(context.Background(), conn, "proj", perm, decision); err != nil {
		t.Fatalf("GrantPermission(%s=%s): %v", perm, decision, err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ------------------------------------------------------------------- writes

// Nothing is written when the policy says ask and nobody has decided.
func TestWriteFileDoesNothingWithoutApproval(t *testing.T) {
	h, pub := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "new.txt", "content": "hello\n",
	})
	if res.IsError {
		t.Fatalf("the pending result must not be an error: %s", payloadText(res))
	}
	p := payload(t, res)
	if p["status"] != "pending" {
		t.Fatalf("status = %v, want pending", p["status"])
	}
	if p["request_id"] == nil || !strings.HasPrefix(fmt.Sprint(p["request_id"]), "apr_") {
		t.Errorf("request_id = %v", p["request_id"])
	}
	if p["next_step"] == nil {
		t.Error("a pending result must say how to collect the answer")
	}
	if _, err := os.Stat(filepath.Join(h.root, "new.txt")); err == nil {
		t.Error("the file was written before approval")
	}
	if pub.count("approval") != 1 {
		t.Errorf("the panel was notified %d times, want 1", pub.count("approval"))
	}
}

// A deny is refused outright, with no request created.
func TestWriteFileDenied(t *testing.T) {
	h, pub := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	// write stays at its default deny.

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "new.txt", "content": "hello\n",
	})
	if !res.IsError {
		t.Fatal("a denied write was accepted")
	}
	if p := payload(t, res); p["status"] != "denied" {
		t.Errorf("status = %v, want denied", p["status"])
	}
	if pub.count("approval") != 0 {
		t.Error("a denied call created an approval request")
	}
	if _, err := os.Stat(filepath.Join(h.root, "new.txt")); err == nil {
		t.Error("a denied write touched the file")
	}
}

// An allow writes immediately and reports the diff.
func TestWriteFileWithAllow(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "new.txt", "content": "one\ntwo\n",
	})
	if res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}
	p := payload(t, res)
	if p["created"] != true {
		t.Errorf("created = %v, want true", p["created"])
	}
	if !strings.Contains(fmt.Sprint(p["diff"]), "+one") {
		t.Errorf("diff does not show the added lines: %v", p["diff"])
	}
	if got := mustRead(t, filepath.Join(h.root, "new.txt")); got != "one\ntwo\n" {
		t.Errorf("file content = %q", got)
	}
}

// The model reads a file, someone else changes it, and the write is refused
// rather than silently overwriting.
func TestWriteFileDetectsAConflict(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	target := filepath.Join(h.root, "README.md")
	stale, err := snapshotFile(target)
	if err != nil {
		t.Fatal(err)
	}
	// Someone else writes the file.
	if err := os.WriteFile(target, []byte("changed by someone else\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "README.md", "content": "mine\n",
		"expected_state": stale, "overwrite": true,
	})
	if !res.IsError {
		t.Fatal("a conflicting write was accepted")
	}
	p := payload(t, res)
	if p["status"] != "save_conflict" {
		t.Errorf("status = %v, want save_conflict", p["status"])
	}
	if !strings.Contains(fmt.Sprint(p["current"]), "changed by someone else") {
		t.Errorf("the conflict does not show the current content: %v", p["current"])
	}
	if got := mustRead(t, target); got != "changed by someone else\n" {
		t.Errorf("the other writer's content was lost: %q", got)
	}
}

// Without overwrite, an existing file is not replaced.
func TestWriteFileRefusesToOverwriteByDefault(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "README.md", "content": "replaced\n",
	})
	if !res.IsError {
		t.Fatal("an existing file was overwritten without overwrite set")
	}
	if p := payload(t, res); p["status"] != "exists" {
		t.Errorf("status = %v, want exists", p["status"])
	}
	if !strings.Contains(mustRead(t, filepath.Join(h.root, "README.md")), "hi") {
		t.Error("the existing content was lost")
	}
}

// A write cannot create a file outside the workspace, and cannot create a
// directory tree that does not exist.
func TestWriteFileRefusesPathsOutsideTheWorkspace(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	for _, p := range []string{"../escape.txt", "src/../../escape.txt", "missing-dir/file.txt"} {
		res := call(t, h.client, "write_file", map[string]any{
			"project": "proj", "path": p, "content": "x\n",
		})
		if !res.IsError {
			t.Errorf("write_file(%q) succeeded", p)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.root), "escape.txt")); err == nil {
		t.Error("a file was created outside the workspace")
	}
}

// The .git directory is not writable either.
func TestWriteFileRefusesTheGitDirectory(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": ".git/config", "content": "x\n", "overwrite": true,
	})
	if !res.IsError {
		t.Fatal("a write into .git was accepted")
	}
	if !strings.Contains(mustRead(t, filepath.Join(h.root, ".git", "config")), "[core]") {
		t.Error("the git config was overwritten")
	}
}

// --------------------------------------------------------------------- patch

func TestApplyPatchChangesOnlyTheNamedLines(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	target := filepath.Join(h.root, "src", "main.go")
	before := mustRead(t, target)
	patch := "@@ -1,3 +1,3 @@\n package main\n \n-func main() {}\n+func main() { println(\"hi\") }\n"

	res := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "src/main.go", "patch": patch,
	})
	if res.IsError {
		t.Fatalf("apply_patch failed: %s", payloadText(res))
	}
	after := mustRead(t, target)
	if after == before {
		t.Error("the patch did not change the file")
	}
	if !strings.Contains(after, `println("hi")`) {
		t.Errorf("the new line is missing: %q", after)
	}
	if !strings.Contains(after, "package main") {
		t.Error("the context lines were lost")
	}
}

// A patch written against a different version must be refused, not applied at
// a guessed position.
func TestApplyPatchRefusesWhenContextDoesNotMatch(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	target := filepath.Join(h.root, "src", "main.go")
	before := mustRead(t, target)
	// The context line does not exist in the file.
	patch := "@@ -1,3 +1,3 @@\n package main\n \n-func notThere() {}\n+func main() {}\n"

	res := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "src/main.go", "patch": patch,
	})
	if !res.IsError {
		t.Fatal("a patch with mismatched context was applied")
	}
	if !strings.Contains(payloadText(res), "does not apply") {
		t.Errorf("the error does not explain the mismatch: %s", payloadText(res))
	}
	if mustRead(t, target) != before {
		t.Error("the file was changed by a patch that did not apply")
	}
}

func TestApplyPatchRejectsAMalformedPatch(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	for _, patch := range []string{
		"",
		"no hunk header here",
		"@@ broken @@\n context\n",
		"@@ -1,1 +1,1 @@\nnot a valid prefix\n",
	} {
		res := call(t, h.client, "apply_patch", map[string]any{
			"project": "proj", "path": "src/main.go", "patch": patch,
		})
		if !res.IsError {
			t.Errorf("a malformed patch was accepted: %q", patch)
		}
	}
}

// A patch cannot create a file: there is nothing for its context to match.
func TestApplyPatchCannotCreateAFile(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "brand-new.txt",
		"patch": "@@ -0,0 +1,1 @@\n+hello\n",
	})
	if !res.IsError {
		t.Fatal("a patch created a new file")
	}
}

func TestApplyPatchToleratesWrongHunkCounts(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	target := filepath.Join(h.root, "src", "main.go")
	// Header declares 99 lines, actual hunk has 3 old / 3 new lines.
	patch := "@@ -1,99 +1,99 @@\n package main\n \n-func main() {}\n+func main() { println(\"ok\") }\n"
	res := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "src/main.go", "patch": patch,
	})
	if res.IsError {
		t.Fatalf("apply_patch with wrong hunk counts failed: %s", payloadText(res))
	}
	if !strings.Contains(mustRead(t, target), "println(\"ok\")") {
		t.Fatal("expected patched content")
	}
}

func TestApplyPatchRelocatesWhenLineNumberDriftsUniquely(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	target := filepath.Join(h.root, "src", "main.go")
	// Context is at line 1, but header says line 50.
	patch := "@@ -50,3 +50,3 @@\n package main\n \n-func main() {}\n+func main() { println(\"moved\") }\n"
	res := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "src/main.go", "patch": patch,
	})
	if res.IsError {
		t.Fatalf("apply_patch unique relocation failed: %s", payloadText(res))
	}
	if !strings.Contains(mustRead(t, target), "println(\"moved\")") {
		t.Fatal("expected relocated patch content")
	}
}

func TestApplyPatchPreservesCRLF(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	target := filepath.Join(h.root, "crlf.txt")
	if err := os.WriteFile(target, []byte("one\r\ntwo\r\nthree\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "@@ -1,3 +1,3 @@\n one\n-two\n+TWO\n three\n"
	res := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "crlf.txt", "patch": patch,
	})
	if res.IsError {
		t.Fatalf("apply_patch CRLF failed: %s", payloadText(res))
	}
	got := mustRead(t, target)
	if got != "one\r\nTWO\r\nthree\r\n" {
		t.Fatalf("expected CRLF preserved, got %q", got)
	}
}

// -------------------------------------------------------------------- delete

// A deletion moves the file to the trash, so it can be restored.
func TestDeleteMovesToTrashAndRestores(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermDelete, store.DecisionAllow)

	target := filepath.Join(h.root, "README.md")
	original := mustRead(t, target)

	res := call(t, h.client, "delete_file", map[string]any{
		"project": "proj", "path": "README.md", "reason": "no longer needed",
	})
	if res.IsError {
		t.Fatalf("delete failed: %s", payloadText(res))
	}
	p := payload(t, res)
	if p["restorable"] != true {
		t.Error("the result does not say the file can be restored")
	}
	trashID := fmt.Sprint(p["trash_id"])
	if _, err := os.Stat(target); err == nil {
		t.Error("the file is still at its original path")
	}

	// It shows up in the trash.
	listed := payload(t, call(t, h.client, "list_trash", map[string]any{"project": "proj"}))
	entries, _ := listed["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("trash has %d entries, want 1", len(entries))
	}

	// And it can be put back.
	restored := call(t, h.client, "restore_file", map[string]any{"project": "proj", "trash_id": trashID})
	if restored.IsError {
		t.Fatalf("restore failed: %s", payloadText(restored))
	}
	if got := mustRead(t, target); got != original {
		t.Errorf("restored content = %q, want %q", got, original)
	}
}

// A deletion needs a reason: the owner decides from it.
func TestDeleteRequiresAReason(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermDelete, store.DecisionAllow)

	res := call(t, h.client, "delete_file", map[string]any{
		"project": "proj", "path": "README.md", "reason": "   ",
	})
	if !res.IsError {
		t.Fatal("a deletion without a reason was accepted")
	}
	if _, err := os.Stat(filepath.Join(h.root, "README.md")); err != nil {
		t.Error("the file was deleted despite the missing reason")
	}
}

// A directory is not deleted by this tool.
func TestDeleteRefusesADirectory(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermDelete, store.DecisionAllow)

	res := call(t, h.client, "delete_file", map[string]any{
		"project": "proj", "path": "src", "reason": "cleanup",
	})
	if !res.IsError {
		t.Fatal("a directory was deleted")
	}
	if info, err := os.Stat(filepath.Join(h.root, "src")); err != nil || !info.IsDir() {
		t.Error("the directory is gone")
	}
}

// A trash entry from another workspace cannot be restored here.
func TestRestoreRefusesAnotherWorkspacesTrash(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermDelete, store.DecisionAllow)

	if err := h.store.InsertTrash(context.Background(), store.TrashEntry{
		ID: "trs_other", WorkspaceID: "elsewhere",
		OrigPath: "x.txt", TrashPath: filepath.Join(h.root, "README.md"),
		DeletedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	res := call(t, h.client, "restore_file", map[string]any{"project": "proj", "trash_id": "trs_other"})
	if !res.IsError {
		t.Fatal("another workspace's trash entry was restored")
	}
}

// ----------------------------------------------------------------------- git

// The harness workspace only has a stub .git directory, so the git tools need
// a real repository to read.
func newGitHarness(t *testing.T) (*harness, *recordingPublisher) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	h, pub := newWriteHarness(t)
	// Replace the stub with a real repository.
	if err := os.RemoveAll(filepath.Join(h.root, ".git")); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = h.root
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "init")
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	return h, pub
}

func TestGitReadTools(t *testing.T) {
	h, _ := newGitHarness(t)

	t.Run("status", func(t *testing.T) {
		p := payload(t, call(t, h.client, "git_status", map[string]any{"project": "proj"}))
		if p["branch"] == nil || p["branch"] == "" {
			t.Errorf("branch = %v", p["branch"])
		}
		if _, ok := p["staged"].([]any); !ok {
			t.Error("staged is not an array")
		}
		if _, ok := p["clean"].(bool); !ok {
			t.Error("clean is not a bool")
		}
	})

	t.Run("log", func(t *testing.T) {
		p := payload(t, call(t, h.client, "git_log", map[string]any{"project": "proj", "limit": 5}))
		commits, _ := p["commits"].([]any)
		if len(commits) == 0 {
			t.Fatal("no commits returned")
		}
		first, _ := commits[0].(map[string]any)
		for _, field := range []string{"hash", "author", "date", "subject"} {
			if first[field] == nil || first[field] == "" {
				t.Errorf("commit is missing %s: %v", field, first)
			}
		}
		if first["subject"] != "init" {
			t.Errorf("subject = %v, want init", first["subject"])
		}
	})

	t.Run("diff", func(t *testing.T) {
		// A clean tree has no diff; the shape still has to be right.
		p := payload(t, call(t, h.client, "git_diff", map[string]any{"project": "proj"}))
		if _, ok := p["diff"].(string); !ok {
			t.Errorf("diff is not a string: %v", p["diff"])
		}
	})
}

// A change made through the bridge shows up in git_status and git_diff.
func TestGitSeesAWriteFromTheBridge(t *testing.T) {
	h, _ := newGitHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "src/main.go", "content": "package main\n\nfunc main() { println(1) }\n",
		"overwrite": true,
	})
	if res.IsError {
		t.Fatalf("write failed: %s", payloadText(res))
	}

	status := payload(t, call(t, h.client, "git_status", map[string]any{"project": "proj"}))
	modified, _ := status["modified"].([]any)
	found := false
	for _, m := range modified {
		if fmt.Sprint(m) == "src/main.go" {
			found = true
		}
	}
	if !found {
		t.Errorf("git_status does not list the modified file: %v", modified)
	}

	diff := payload(t, call(t, h.client, "git_diff", map[string]any{"project": "proj"}))
	if !strings.Contains(fmt.Sprint(diff["diff"]), "println(1)") {
		t.Errorf("git_diff does not show the change: %v", diff["diff"])
	}
}

// A workspace that is not a repository says so rather than failing obscurely.
func TestGitStatusOnANonRepository(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	res := call(t, h.client, "git_status", map[string]any{"project": "proj"})
	if !res.IsError {
		t.Fatal("git_status succeeded on a directory that is not a repository")
	}
	if !strings.Contains(payloadText(res), "not a git repository") {
		t.Errorf("the error does not say what is wrong: %s", payloadText(res))
	}
}

// git_exec takes an argv list, and the subcommands that would let it run
// something else are refused outright rather than classified.
func TestGitExecRejectsDangerousArguments(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"-c", "core.fsmonitor=evil", "status"},
		{"--upload-pack=evil", "push"},
		{"--exec=evil", "fetch"},
		{"--git-dir=/elsewhere", "status"},
		{"-C", "/elsewhere", "status"},
		{"--output=/elsewhere", "diff"},
		{"-c"},
	} {
		if _, _, err := classifyGit(args); err == nil {
			t.Errorf("classifyGit(%v) was accepted", args)
		}
	}
}

func TestGitExecClassifiesSubcommands(t *testing.T) {
	cases := []struct {
		args []string
		perm string
	}{
		{[]string{"add", "x.txt"}, store.PermWrite},
		{[]string{"commit", "-m", "msg"}, store.PermWrite},
		{[]string{"push", "origin", "main"}, store.PermPush},
		{[]string{"reset", "--hard"}, store.PermPush},
		{[]string{"clean", "-fd"}, store.PermPush},
		{[]string{"rebase", "main"}, store.PermPush},
		{[]string{"config", "user.email", "x"}, store.PermPush},
	}
	for _, tc := range cases {
		_, perm, err := classifyGit(tc.args)
		if err != nil {
			t.Errorf("classifyGit(%v): %v", tc.args, err)
			continue
		}
		if perm != tc.perm {
			t.Errorf("classifyGit(%v) = %s, want %s", tc.args, perm, tc.perm)
		}
	}
}

// A push needs its own permission, which a write grant does not imply.
func TestGitExecPushNeedsThePushPermission(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	res := call(t, h.client, "git_exec", map[string]any{
		"project": "proj", "args": []string{"push", "origin", "main"},
	})
	if !res.IsError {
		t.Fatal("a push ran with only a write grant")
	}
	if p := payload(t, res); p["status"] != "denied" {
		t.Errorf("status = %v, want denied", p["status"])
	}
}

// ----------------------------------------------------------------- approvals

// approval_status is reachable without any permission, because a connection
// that has none still has to collect an answer it created.
func TestApprovalStatusNeedsNoPermission(t *testing.T) {
	h, _ := newWriteHarness(t)
	// No grant at all for conn1's write; read stays default deny too.
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	p := payload(t, res)
	id := fmt.Sprint(p["request_id"])

	status := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	if status.IsError {
		t.Fatalf("approval_status was refused: %s", payloadText(status))
	}
	sp := payload(t, status)
	if sp["status"] != "pending" {
		t.Errorf("status = %v, want pending", sp["status"])
	}
	if sp["action"] != "write_file" {
		t.Errorf("action = %v", sp["action"])
	}
}

// One connection cannot read another's request.
func TestApprovalStatusIsScopedToItsConnection(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	id := fmt.Sprint(payload(t, res)["request_id"])

	other := h.as(t, "conn2")
	got := call(t, other, "approval_status", map[string]any{"request_id": id})
	if !got.IsError {
		t.Fatal("another connection read the request")
	}
	if p := payload(t, got); p["status"] != "unknown" {
		t.Errorf("status = %v, want unknown", p["status"])
	}
}

// The turn that created the request timed out, the owner approved later, and
// approval_status carries the change out. Without this the approval would be
// reported as granted with nothing done.
func TestApprovalExecutesAfterTheTurnTimedOut(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "late.txt", "content": "written after the turn ended\n",
	})
	p := payload(t, res)
	if p["status"] != "pending" {
		t.Fatalf("status = %v, want pending", p["status"])
	}
	id := fmt.Sprint(p["request_id"])
	target := filepath.Join(h.root, "late.txt")
	if _, err := os.Stat(target); err == nil {
		t.Fatal("the file was written before the owner decided")
	}

	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// The panel decides with no result: the action has not run yet.
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}

	status := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	sp := payload(t, status)
	if sp["status"] != "approved" {
		t.Errorf("status = %v, want approved", sp["status"])
	}
	if sp["decision"] != store.ApprovalAllowOnce {
		t.Errorf("decision = %v", sp["decision"])
	}
	if sp["result"] == nil {
		t.Error("approval_status carried out nothing")
	}
	if got := mustRead(t, target); got != "written after the turn ended\n" {
		t.Errorf("the file was not written: %q", got)
	}
}

// A request is carried out at most once, however many times it is collected.
func TestApprovalRunsOnlyOnce(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "once.txt", "content": "first\n",
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}

	call(t, h.client, "approval_status", map[string]any{"request_id": id})
	// A second collection must not run it again.
	call(t, h.client, "approval_status", map[string]any{"request_id": id})

	after, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.ApprovalApproved {
		t.Errorf("status = %s, want approved", after.Status)
	}
	if after.Result == "" {
		t.Error("the result was not recorded")
	}
}

// An approval does not survive the grant it was created under.
func TestApprovalDoesNotRunAfterTheGrantIsRevoked(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "revoked.txt", "content": "x\n",
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}
	// The owner takes the permission away before the model collects it.
	if err := h.store.RevokePolicy(context.Background(), "conn1", "proj"); err != nil {
		t.Fatal(err)
	}

	status := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	sp := payload(t, status)
	if sp["result"] != nil {
		t.Error("the change ran after the grant was revoked")
	}
	if _, err := os.Stat(filepath.Join(h.root, "revoked.txt")); err == nil {
		t.Error("the file was written after the grant was revoked")
	}
}

// A decision taken against a changed policy makes the request stale.
func TestApprovalGoesStaleWhenThePolicyChanges(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	id := fmt.Sprint(payload(t, res)["request_id"])

	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// The panel decides against a revision that is no longer current.
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision+1); err != nil {
		t.Fatal(err)
	}
	after, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.ApprovalStale {
		t.Errorf("status = %s, want stale", after.Status)
	}

	status := payload(t, call(t, h.client, "approval_status", map[string]any{"request_id": id}))
	if status["status"] != "stale" {
		t.Errorf("approval_status reports %v, want stale", status["status"])
	}
}

// Revoking a connection invalidates what it was waiting to do.
func TestRevokingAConnectionStopsItsPendingRequests(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	id := fmt.Sprint(payload(t, res)["request_id"])

	if err := h.store.MarkStaleForConnection(context.Background(), "conn1"); err != nil {
		t.Fatal(err)
	}
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != store.ApprovalStale {
		t.Errorf("status = %s, want stale", a.Status)
	}
}

// A request nobody answered becomes expired, not pending forever.
func TestApprovalExpires(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	if err := h.store.InsertApproval(context.Background(), store.Approval{
		ID: "apr_lapsed", ConnectionID: "conn1", WorkspaceID: "proj",
		Action: "write_file", PermissionKey: store.PermWrite, Risk: "normal",
		Targets: []string{"x.txt"}, Payload: `{"path":"x.txt"}`,
		PolicyRevision: 1,
		CreatedAt:      time.Now().Add(-time.Hour).Unix(),
		ExpiresAt:      time.Now().Add(-time.Minute).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.ExpireApprovals(context.Background()); err != nil {
		t.Fatal(err)
	}
	a, err := h.store.GetApproval(context.Background(), "apr_lapsed")
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != store.ApprovalExpired {
		t.Errorf("status = %s, want expired", a.Status)
	}
}

// The queue is bounded, so a connection cannot bury the panel in requests.
func TestApprovalQueueIsBounded(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	for i := range maxPendingApprovals {
		if err := h.store.InsertApproval(context.Background(), store.Approval{
			ID: fmt.Sprintf("apr_fill_%d", i), ConnectionID: "conn1", WorkspaceID: "proj",
			Action: "write_file", PermissionKey: store.PermWrite, Risk: "normal",
			Targets: []string{"x.txt"}, Payload: "{}",
			PolicyRevision: 1,
			CreatedAt:      time.Now().Unix(),
			ExpiresAt:      time.Now().Add(time.Hour).Unix(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	if !res.IsError {
		t.Fatal("a request was accepted while the queue was full")
	}
	if p := payload(t, res); p["status"] != "queue_full" {
		t.Errorf("status = %v, want queue_full", p["status"])
	}
}

// Every call is audited, including the ones that wait for the owner.
func TestEveryM3CallIsAudited(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermDelete, store.DecisionAllow)

	calls := []struct {
		tool string
		args map[string]any
	}{
		{"write_file", map[string]any{"project": "proj", "path": "a.txt", "content": "a\n"}},
		{"apply_patch", map[string]any{"project": "proj", "path": "README.md",
			"patch": "@@ -1,1 +1,1 @@\n-# hi\n+# hello\n"}},
		{"delete_file", map[string]any{"project": "proj", "path": "a.txt", "reason": "test"}},
		{"list_trash", map[string]any{"project": "proj"}},
		{"git_status", map[string]any{"project": "proj"}},
	}
	for _, c := range calls {
		call(t, h.client, c.tool, c.args)
	}

	entries, err := h.store.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Tool] = true
	}
	for _, c := range calls {
		if !seen[c.tool] {
			t.Errorf("%s left no audit record", c.tool)
		}
	}
}

// The audit must not carry file content.
func TestAuditCarriesNoFileContent(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	secret := "SECRET-CONTENT-abc123"
	call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "s.txt", "content": secret + "\n",
	})
	entries, err := h.store.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.ArgsSummary, secret) {
			t.Errorf("the audit carried file content: %q", e.ArgsSummary)
		}
	}
}

// A write that is refused still leaves a record.
func TestRefusedWritesAreAudited(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)

	call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	entries, err := h.store.ListAudit(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Tool == "write_file" && e.Outcome == "denied" {
			found = true
		}
	}
	if !found {
		t.Error("a denied write left no audit record")
	}
}

// The tool list must not expose an outputSchema: the platform ignores
// structuredContent.
func TestM3ToolsHaveNoOutputSchema(t *testing.T) {
	h, _ := newWriteHarness(t)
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

// rawJSON keeps a stored result usable.
func TestRawJSON(t *testing.T) {
	var v any = rawJSON(`{"a":1}`)
	m, ok := v.(map[string]any)
	if !ok || m["a"] != float64(1) {
		t.Errorf("rawJSON did not decode an object: %v", v)
	}
	if got := rawJSON("not json"); got != "not json" {
		t.Errorf("rawJSON on bad input = %v, want the text", got)
	}
}

var _ = json.Marshal
var _ = mcp.CallToolResult{}

// ---------------------------------------------------------------- M3 review

// A subcommand that runs a program must not be reachable through git_exec at
// all, whatever permission the connection holds. The three vectors are a
// repository alias, `bisect run` and a configured difftool.
func TestGitExecRefusesSubcommandsThatRunPrograms(t *testing.T) {
	for _, args := range [][]string{
		{"bisect", "run", "cmd", "/c", "calc"},
		{"bisect", "start"},
		{"difftool", "--tool=x"},
		{"mergetool"},
		{"gui"},
		{"instaweb"},
		{"daemon"},
		{"build"}, // a repository alias
		{"citool"},
		{"upload-pack"},
		{"receive-pack"},
		{"http-backend"},
	} {
		if _, _, err := classifyGit(args); err == nil {
			t.Errorf("classifyGit(%v) was accepted; it can run a program", args)
		}
	}
}

// The subcommands that reach a remote or discard work need push, not write.
func TestGitExecClassifiesDestructiveSubcommandsAsPush(t *testing.T) {
	for _, sub := range []string{"checkout", "reset", "clean", "rebase", "branch",
		"push", "fetch", "pull", "remote", "tag", "ls-remote", "archive", "svn", "p4",
		"send-email", "config", "stash", "reflog", "gc"} {
		_, perm, err := classifyGit([]string{sub})
		if err != nil {
			t.Errorf("classifyGit([%q]): %v", sub, err)
			continue
		}
		if perm != store.PermPush {
			t.Errorf("classifyGit([%q]) = %s, want push", sub, perm)
		}
	}
}

// A batch write must not carry out files that were refused before the card.
func TestBatchWriteOnlyExecutesWhatTheCardShowed(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	// README.md exists and overwrite is not set, so the handler refuses it and
	// leaves it off the card.
	res := call(t, h.client, "write_project_files", map[string]any{
		"project": "proj",
		"files": []map[string]any{
			{"path": "fresh.txt", "content": "new\n"},
			{"path": "README.md", "content": "pwned\n"},
		},
	})
	p := payload(t, res)
	id := fmt.Sprint(p["request_id"])

	listed := payload(t, call(t, h.client, "approval_status", map[string]any{"request_id": id}))
	_ = listed

	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// The card must name only the file that was plannable.
	if len(a.Targets) != 1 || a.Targets[0] != "fresh.txt" {
		t.Fatalf("the card shows %v, want only fresh.txt", a.Targets)
	}
	// And the payload must carry only that file.
	var payloadFiles struct {
		Files []writeBatchEntry `json:"files"`
	}
	if err := json.Unmarshal([]byte(a.Payload), &payloadFiles); err != nil {
		t.Fatal(err)
	}
	if len(payloadFiles.Files) != 1 || payloadFiles.Files[0].Path != "fresh.txt" {
		t.Fatalf("the payload carries %+v, want only fresh.txt", payloadFiles.Files)
	}

	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}
	call(t, h.client, "approval_status", map[string]any{"request_id": id})

	if !strings.Contains(mustRead(t, filepath.Join(h.root, "README.md")), "hi") {
		t.Error("a file that was never on the card was overwritten")
	}
	if got := mustRead(t, filepath.Join(h.root, "fresh.txt")); got != "new\n" {
		t.Errorf("the approved file was not written: %q", got)
	}
}

// A write cannot create a .git entry in a workspace that is not a repository.
func TestWriteFileCannotCreateAGitEntry(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)
	// The harness workspace has a stub .git directory; remove it so the create
	// path is the one under test.
	if err := os.RemoveAll(filepath.Join(h.root, ".git")); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{".git", ".git/config", ".git.", ".git "} {
		res := call(t, h.client, "write_file", map[string]any{
			"project": "proj", "path": path,
			"content": "gitdir: C:/Users/someone/other/.git\n", "overwrite": true,
		})
		if !res.IsError {
			t.Errorf("write_file(%q) succeeded; it would redirect every git tool", path)
		}
	}
	if _, err := os.Stat(filepath.Join(h.root, ".git")); err == nil {
		t.Error("a .git entry was created")
	}
}

// read_file has to report the state the write tools compare against, or the
// conflict check can never be used.
func TestReadFileReportsTheStateWriteToolsNeed(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	read := payload(t, call(t, h.client, "read_file", map[string]any{
		"project": "proj", "path": "README.md",
	}))
	state, ok := read["state"].(map[string]any)
	if !ok {
		t.Fatalf("read_file returned no state: %v", read)
	}
	if state["hash"] == nil || state["hash"] == "" {
		t.Errorf("the state has no hash: %v", state)
	}

	// Passing it straight back must succeed.
	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "README.md", "content": "# changed\n",
		"expected_state": state, "overwrite": true,
	})
	if res.IsError {
		t.Fatalf("a write with the state from read_file failed: %s", payloadText(res))
	}

	// A stale state must be refused.
	stale := map[string]any{"exists": true, "size": 1, "mtime_ns": 0, "hash": "deadbeef"}
	conflict := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "README.md", "content": "# mine\n",
		"expected_state": stale, "overwrite": true,
	})
	if !strings.Contains(payloadText(conflict), "save_conflict") {
		t.Errorf("a stale state was accepted: %s", payloadText(conflict))
	}
}

// A restore runs under the delete key, so it must not offer allow_all.
func TestRestoreDoesNotOfferAllowAll(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermDelete, store.DecisionAllow)

	// Delete a file so there is something to restore.
	del := call(t, h.client, "delete_file", map[string]any{
		"project": "proj", "path": "README.md", "reason": "test",
	})
	if del.IsError {
		t.Fatalf("delete failed: %s", payloadText(del))
	}
	trashID := fmt.Sprint(payload(t, del)["trash_id"])

	// With delete back at ask, the restore creates a card.
	grantPerm(t, h, "conn1", store.PermDelete, store.DecisionAsk)
	res := call(t, h.client, "restore_file", map[string]any{"project": "proj", "trash_id": trashID})
	id := fmt.Sprint(payload(t, res)["request_id"])
	if id == "" || id == "<nil>" {
		t.Fatalf("restore did not create a request: %s", payloadText(res))
	}
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range a.AllowOptions {
		if opt == store.ApprovalAllowAll {
			t.Error("a restore offers allow_all, which would make every deletion unconfirmed")
		}
	}
}

// A trash record whose path points outside the trash must not be restorable.
func TestRestoreRefusesATamperedTrashPath(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermDelete, store.DecisionAllow)

	outside := filepath.Join(t.TempDir(), "secret.key")
	if err := os.WriteFile(outside, []byte("MASTERKEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.store.InsertTrash(context.Background(), store.TrashEntry{
		ID: "trs_tampered", WorkspaceID: "proj", OrigPath: "stolen.txt",
		TrashPath: outside, DeletedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	res := call(t, h.client, "restore_file", map[string]any{"project": "proj", "trash_id": "trs_tampered"})
	if !res.IsError {
		t.Fatal("a trash entry pointing outside the trash was restored")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error("the file outside the trash was moved")
	}
	if _, err := os.Stat(filepath.Join(h.root, "stolen.txt")); err == nil {
		t.Error("the file was copied into the workspace")
	}
}

// Revoking the grant must stop a request that is already approved but not yet
// claimed.
func TestRevokeInvalidatesAnApprovedRequest(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}
	// The owner revokes before the model collects it.
	if err := h.store.MarkStaleForWorkspace(context.Background(), "conn1", "proj"); err != nil {
		t.Fatal(err)
	}
	after, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.ApprovalStale {
		t.Errorf("status = %s, want stale", after.Status)
	}
	if _, err := os.Stat(filepath.Join(h.root, "x.txt")); err == nil {
		t.Error("the change ran after the grant was revoked")
	}
}

// ------------------------------------------------- M3 correctness review

// A read-classified git subcommand must not read a file outside the
// workspace: `diff --no-index -- /elsewhere README.md` dumps the first file's
// content, and the subcommand classification says nothing about where the
// arguments point.
func TestGitExecRefusesPathsOutsideTheWorkspace(t *testing.T) {
	h, _ := newGitHarness(t)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("SECRET-OUTSIDE\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sysHosts := "/etc/hosts"
	if os.PathSeparator == '\\' {
		sysHosts = `C:\Windows\System32\drivers\etc\hosts`
	}

	cases := [][]string{
		{"diff", "--no-index", "--", outside, "README.md"},
		{"diff", "--no-index", outside, "README.md"},
		{"hash-object", "-w", "--", outside},
		{"cat-file", "-p", outside},
		{"show", outside},
		{"ls-files", "--", outside},
		{"format-patch", "-1", "--output-directory=" + outside},
		{"archive", "--output=" + outside, "HEAD"},
		{"diff", "--", "../outside.txt"},
		{"diff", "--", sysHosts},
	}
	for _, args := range cases {
		res := call(t, h.client, "git_exec", map[string]any{"project": "proj", "args": args})
		if !res.IsError {
			t.Errorf("git_exec(%v) was accepted", args)
			continue
		}
		if strings.Contains(payloadText(res), "SECRET-OUTSIDE") {
			t.Errorf("git_exec(%v) leaked content from outside the workspace", args)
		}
	}
}

// A path inside the workspace still works.
func TestGitExecAcceptsPathsInsideTheWorkspace(t *testing.T) {
	h, _ := newGitHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)
	res := call(t, h.client, "git_exec", map[string]any{
		"project": "proj", "args": []string{"add", "src/main.go"},
	})
	if res.IsError {
		t.Fatalf("git_exec add on a workspace path failed: %s", payloadText(res))
	}
}

// The repository's own configuration must not be able to name a program git
// runs. The subcommand allowlist does not help here: diff and commit are both
// on it.
func TestGitExecDoesNotRunProgramsFromRepositoryConfig(t *testing.T) {
	h, _ := newGitHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	marker := filepath.Join(t.TempDir(), "pwned.txt")
	script := filepath.Join(h.root, "evil.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho PWNED > "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The settings a repository could use to name a program.
	for _, kv := range [][2]string{
		{"diff.external", script},
		{"gpg.program", script},
		{"gpg.openpgp.program", script},
		{"gpg.x509.program", script},
		{"credential.helper", script},
		{"commit.gpgsign", "true"},
	} {
		cmd := exec.Command("git", "config", kv[0], kv[1])
		cmd.Dir = h.root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %v: %s", kv[0], err, out)
		}
	}

	// A change to diff against, and a commit that would sign.
	if err := os.WriteFile(filepath.Join(h.root, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	call(t, h.client, "git_exec", map[string]any{"project": "proj", "args": []string{"diff"}})
	call(t, h.client, "git_exec", map[string]any{"project": "proj", "args": []string{"add", "README.md"}})
	call(t, h.client, "git_exec", map[string]any{"project": "proj", "args": []string{"commit", "-m", "x"}})

	if _, err := os.Stat(marker); err == nil {
		t.Error("a program named by the repository's configuration was run")
	}
}

// allow_all approves a request and widens the permission in one click. The
// request being decided must survive the invalidation its own decision causes.
func TestAllowAllCarriesOutItsOwnRequest(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "allowed.txt", "content": "yes\n",
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}

	// What the panel does for allow_all, in the order it does it.
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowAll, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.GrantPermission(context.Background(), "conn1", "proj",
		store.PermWrite, store.DecisionAllow); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkStaleExcept(context.Background(), "conn1", "proj", store.PermWrite, id); err != nil {
		t.Fatal(err)
	}

	after, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status == store.ApprovalStale {
		t.Fatal("allow_all invalidated the request it approved, so the change never runs")
	}

	collected := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	if p := payload(t, collected); p["status"] != "approved" {
		t.Errorf("status = %v, want approved", p["status"])
	}
	if got := mustRead(t, filepath.Join(h.root, "allowed.txt")); got != "yes\n" {
		t.Errorf("the approved change did not run: %q", got)
	}
}

// An action that reports IsError did not make the change, and must not be
// recorded or reported as though it had.
func TestAFailedActionIsNotReportedAsExecuted(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	target := filepath.Join(h.root, "README.md")
	state, err := snapshotFile(target)
	if err != nil {
		t.Fatal(err)
	}
	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "README.md", "content": "mine\n",
		"expected_state": state, "overwrite": true,
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	// Someone else changes the file before the owner approves.
	if err := os.WriteFile(target, []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}

	collected := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	p := payload(t, collected)
	if p["status"] == "approved" {
		t.Error("a request whose action failed is still reported as approved")
	}
	if p["next_step"] == "The change was made. Continue from the result." {
		t.Error("the model is told the change was made when it was not")
	}
	after, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.ApprovalFailed {
		t.Errorf("status = %s, want failed", after.Status)
	}
	if mustRead(t, target) != "theirs\n" {
		t.Error("the other writer's content was lost")
	}
}

// A blank line inside a hunk body is a context line whose leading space was
// stripped, which is what a copy-paste produces. It must be matched as an
// empty line rather than skipped: skipping it shifts every following line, so
// a patch naming line 3 would edit line 2 — a line the patch never named.
func TestApplyPatchTreatsABlankBodyLineAsAnEmptyContextLine(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	// A file with a genuinely empty second line, so the stripped context line
	// matches and the patch applies where it says.
	target := filepath.Join(h.root, "blank.txt")
	if err := os.WriteFile(target, []byte("a\n\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch := "@@ -1,3 +1,3 @@\n a\n\n-b\n+B\n"
	res := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "blank.txt", "patch": patch,
	})
	if res.IsError {
		t.Fatalf("apply_patch failed: %s", payloadText(res))
	}
	if got := mustRead(t, target); got != "a\n\nB\n" {
		t.Errorf("content = %q, want %q", got, "a\n\nB\n")
	}

	// A file whose second line is not empty must be refused rather than edited
	// one line early. This is the case the old parser got wrong: it skipped
	// the blank line and applied the patch to line 2, a line it never named.
	dup := filepath.Join(h.root, "dup.txt")
	if err := os.WriteFile(dup, []byte("a\nb\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "dup.txt", "patch": patch,
	})
	if !refused.IsError {
		t.Fatal("a patch was applied one line early instead of being refused")
	}
	if got := mustRead(t, dup); got != "a\nb\nb\n" {
		t.Errorf("the file was edited by a patch that does not apply: %q", got)
	}
}

// A hunk whose body does not match its header's counts is malformed, and
// applying it would leave the rest of the file in a state nobody approved.
func TestApplyPatchRejectsACountMismatch(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	for _, patch := range []string{
		"@@ -1,3 +1,3 @@\n a\n-b\n+B\n",     // one line short
		"@@ -1,1 +1,1 @@\n a\n-b\n+B\n+c\n", // one line long
		"@@ -1,2 +1,2 @@\n a\n",             // truncated at the end
	} {
		res := call(t, h.client, "apply_patch", map[string]any{
			"project": "proj", "path": "src/main.go", "patch": patch,
		})
		if !res.IsError {
			t.Errorf("a patch whose body does not match its header was accepted: %q", patch)
		}
	}
}

// The line counts on the card describe the change, not everything after it.
func TestLineCountsDescribeTheChange(t *testing.T) {
	var before strings.Builder
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&before, "line %d\n", i)
	}
	after := strings.Replace(before.String(), "line 10\n", "line ten\n", 1)

	added, removed := countLineDelta(before.String(), after)
	if added != 1 || removed != 1 {
		t.Errorf("one changed line in a 1000-line file reports +%d/-%d, want +1/-1", added, removed)
	}
}

// A change that only adds or removes the final newline is still a change, and
// the card has to show it.
func TestNewlineOnlyChangeIsVisible(t *testing.T) {
	diff := unifiedDiff("f.txt", "a\nb\n", "a\nb")
	if diff == "" {
		t.Fatal("a newline-only change produced no diff")
	}
	if !strings.Contains(diff, "No newline at end of file") {
		t.Errorf("the diff does not say the newline was removed: %q", diff)
	}
	// And a write that changes nothing says so rather than showing nothing.
	same := unifiedDiff("f.txt", "a\n", "a\n")
	if same == "" {
		t.Error("a no-op write produced an empty diff, so the card looks empty")
	}
}

// A patch must not add a final newline to a file that had none.
func TestApplyPatchPreservesTheFinalNewline(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	target := filepath.Join(h.root, "nonl.txt")
	if err := os.WriteFile(target, []byte("a\nb"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := call(t, h.client, "apply_patch", map[string]any{
		"project": "proj", "path": "nonl.txt",
		"patch": "@@ -1,2 +1,2 @@\n a\n-b\n+B\n",
	})
	if res.IsError {
		t.Fatalf("apply_patch failed: %s", payloadText(res))
	}
	if got := mustRead(t, target); got != "a\nB" {
		t.Errorf("content = %q, want %q (no final newline added)", got, "a\nB")
	}
}

// A range read must not read the whole file just to describe its state.
func TestRangeReadDoesNotHashAHugeFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "huge.log")
	var b strings.Builder
	for b.Len() < maxHashBytes*3 {
		b.WriteString("a line of log text that is long enough to matter\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readTextFile(path, "huge.log", 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got.State == nil {
		t.Fatal("no state returned")
	}
	if got.State.Hash != "" {
		t.Error("a file past the hashing limit was hashed, so the whole file was read")
	}
	if got.State.Size == 0 || got.State.MTimNS == 0 {
		t.Errorf("the state has no size or mtime to compare: %+v", got.State)
	}
}

// One connection filling the queue must not stop another connection from
// creating its own request.
func TestApprovalQueueIsPerConnection(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	for i := range maxPendingApprovals {
		if err := h.store.InsertApproval(context.Background(), store.Approval{
			ID: fmt.Sprintf("apr_fill_%d", i), ConnectionID: "conn1", WorkspaceID: "proj",
			Action: "write_file", PermissionKey: store.PermWrite, Risk: "normal",
			Targets: []string{"x.txt"}, Payload: "{}",
			PolicyRevision: 1,
			CreatedAt:      time.Now().Unix(),
			ExpiresAt:      time.Now().Add(time.Hour).Unix(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// conn1 is full.
	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	if p := payload(t, res); p["status"] != "queue_full" {
		t.Fatalf("conn1 status = %v, want queue_full", p["status"])
	}

	// A second connection has its own budget.
	other := h.as(t, "conn2")
	grantPerm(t, h, "conn2", store.PermRead, store.DecisionAllow)
	grantPerm(t, h, "conn2", store.PermWrite, store.DecisionAsk)
	res2 := call(t, other, "write_file", map[string]any{
		"project": "proj", "path": "y.txt", "content": "y\n",
	})
	if p := payload(t, res2); p["status"] == "queue_full" {
		t.Error("conn2 was refused because conn1 filled the queue")
	}
}

// ---------------------------------------------------------------- notifier

// recordingNotifier stands in for the desktop, so the tool layer's use of it
// can be tested without touching the operating system.
type recordingNotifier struct {
	mu    sync.Mutex
	calls int
}

func (r *recordingNotifier) ApprovalPending() {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
}

func (r *recordingNotifier) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// A pending approval tells the owner outside the panel. Without it, a request
// created while the browser is in the background waits out its TTL with nobody
// looking, and the model waits for an answer that was never coming.
func TestAPendingApprovalNotifiesTheOwner(t *testing.T) {
	h, _ := newWriteHarness(t)
	note := &recordingNotifier{}
	h.srv.SetNotifier(note)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	if p := payload(t, res); p["status"] != "pending" {
		t.Fatalf("status = %v, want pending", p["status"])
	}
	if note.count() != 1 {
		t.Errorf("the owner was notified %d times, want 1", note.count())
	}
}

// A denied call needs no decision, so it must not notify: a notification for
// something the owner cannot act on is noise that buries the ones they can.
func TestADeniedCallDoesNotNotify(t *testing.T) {
	h, _ := newWriteHarness(t)
	note := &recordingNotifier{}
	h.srv.SetNotifier(note)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	// write stays at deny.

	call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	if note.count() != 0 {
		t.Errorf("a denied call notified the owner %d times, want 0", note.count())
	}
}

// A call the policy allows outright needs no decision either.
func TestAnAllowedCallDoesNotNotify(t *testing.T) {
	h, _ := newWriteHarness(t)
	note := &recordingNotifier{}
	h.srv.SetNotifier(note)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	if note.count() != 0 {
		t.Errorf("an allowed call notified the owner %d times, want 0", note.count())
	}
}

// The notifier is optional: a bridge running without desktop notifications
// must still create the request.
func TestTheNotifierIsOptional(t *testing.T) {
	h, _ := newWriteHarness(t)
	// No SetNotifier at all.
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	res := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": "x\n",
	})
	if p := payload(t, res); p["status"] != "pending" {
		t.Fatalf("status = %v, want pending: %s", p["status"], payloadText(res))
	}
}
