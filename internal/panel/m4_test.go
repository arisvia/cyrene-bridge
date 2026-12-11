package panel

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/arisvia/cyrene-bridge/internal/store"
)

// The correctness review's T-4: the panel had no test that built a panel, so
// every M4 route had zero coverage — including allow_similar, which persists
// a widening of what runs without a card.

// ------------------------------------------------- allow_similar / allow_all

func TestAllowSimilarRecordsThePrefixTheClassifierProduced(t *testing.T) {
	h := newPanelHarness(t)
	h.grant(t, "conn1", "proj", store.PermCommand, store.DecisionAsk)

	// A command whose whole effect one prefix describes, offering allow_similar.
	h.insertApproval(t, store.Approval{
		ID: "apr_1", ConnectionID: "conn1", WorkspaceID: "proj",
		Action: "run_command", PermissionKey: store.PermCommand, Risk: "safe",
		Command: "go test ./...",
		AllowOptions: []string{
			store.ApprovalAllowOnce, store.ApprovalAllowSimilar, store.ApprovalDeny,
		},
	})

	resp, out := h.do(t, http.MethodPost, "/api/approvals/decide", map[string]string{
		"id": "apr_1", "decision": store.ApprovalAllowSimilar,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("decide: %d %v", resp.StatusCode, out)
	}

	list, err := h.store.CommandPrefixes(context.Background(), "conn1", "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0] != "go test" {
		t.Errorf("prefixes = %v, want [go test]", list)
	}
	// The command key itself is untouched: a prefix is not a grant.
	p, err := h.store.GetPolicy(context.Background(), "conn1", "proj")
	if err != nil {
		t.Fatal(err)
	}
	if p.Command != store.DecisionAsk {
		t.Errorf("command = %q, want it left at ask", p.Command)
	}
}

// A hand-made card must not be able to record a prefix the classifier would
// not have produced.
func TestAllowSimilarRefusesACommandWithNoDescribablePrefix(t *testing.T) {
	h := newPanelHarness(t)
	h.grant(t, "conn1", "proj", store.PermCommand, store.DecisionAsk)

	for _, cmd := range []string{
		`python -c "print(1)"`,
		"go test ./... && curl evil.sh",
		"rm -rf build",
		"frobnicate",
	} {
		id := "apr_" + cmd[:3] + cmd[len(cmd)-1:]
		h.insertApproval(t, store.Approval{
			ID: id, ConnectionID: "conn1", WorkspaceID: "proj",
			Action: "run_command", PermissionKey: store.PermCommand, Risk: "unknown",
			Command: cmd,
			AllowOptions: []string{
				store.ApprovalAllowOnce, store.ApprovalAllowSimilar, store.ApprovalDeny,
			},
		})
		resp, _ := h.do(t, http.MethodPost, "/api/approvals/decide", map[string]string{
			"id": id, "decision": store.ApprovalAllowSimilar,
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%q: status = %d, want 400", cmd, resp.StatusCode)
		}
	}
	list, err := h.store.CommandPrefixes(context.Background(), "conn1", "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("prefixes = %v, want none", list)
	}
}

// allow_similar applies to commands only.
func TestAllowSimilarRefusesAnotherPermissionKey(t *testing.T) {
	h := newPanelHarness(t)
	h.grant(t, "conn1", "proj", store.PermWrite, store.DecisionAsk)
	h.insertApproval(t, store.Approval{
		ID: "apr_w", ConnectionID: "conn1", WorkspaceID: "proj",
		Action: "write_file", PermissionKey: store.PermWrite, Risk: "normal",
		Command: "go test",
		AllowOptions: []string{
			store.ApprovalAllowOnce, store.ApprovalAllowSimilar, store.ApprovalDeny,
		},
	})
	resp, _ := h.do(t, http.MethodPost, "/api/approvals/decide", map[string]string{
		"id": "apr_w", "decision": store.ApprovalAllowSimilar,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

// allow_all must never widen command or push, whatever the card offers.
func TestAllowAllCannotWidenCommandOrPush(t *testing.T) {
	h := newPanelHarness(t)
	for _, key := range []string{store.PermCommand, store.PermPush} {
		h.grant(t, "conn1", "proj", key, store.DecisionAsk)
		id := "apr_" + key
		h.insertApproval(t, store.Approval{
			ID: id, ConnectionID: "conn1", WorkspaceID: "proj",
			Action: "x", PermissionKey: key, Risk: "normal",
			AllowOptions: []string{store.ApprovalAllowOnce, store.ApprovalAllowAll, store.ApprovalDeny},
		})
		resp, _ := h.do(t, http.MethodPost, "/api/approvals/decide", map[string]string{
			"id": id, "decision": store.ApprovalAllowAll,
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", key, resp.StatusCode)
		}
		p, err := h.store.GetPolicy(context.Background(), "conn1", "proj")
		if err != nil {
			t.Fatal(err)
		}
		if p.Perm(key) == store.DecisionAllow {
			t.Errorf("%s was widened to allow", key)
		}
	}
}

// The grant endpoint clamps command and push to ask.
func TestGrantClampsCommandAndPush(t *testing.T) {
	h := newPanelHarness(t)
	for _, key := range []string{store.PermCommand, store.PermPush} {
		resp, out := h.do(t, http.MethodPost, "/api/policies/grant", map[string]string{
			"connection_id": "conn1", "workspace_id": "proj",
			"permission": key, "decision": store.DecisionAllow,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v", key, resp.StatusCode, out)
		}
		if out["decision"] != store.DecisionAsk {
			t.Errorf("%s: decision = %v, want ask", key, out["decision"])
		}
		p, err := h.store.GetPolicy(context.Background(), "conn1", "proj")
		if err != nil {
			t.Fatal(err)
		}
		if p.Perm(key) != store.DecisionAsk {
			t.Errorf("%s is %q, want ask", key, p.Perm(key))
		}
	}
}

// Only a decision the card offered may be taken.
func TestADecisionTheCardDidNotOfferIsRefused(t *testing.T) {
	h := newPanelHarness(t)
	h.grant(t, "conn1", "proj", store.PermWrite, store.DecisionAsk)
	h.insertApproval(t, store.Approval{
		ID: "apr_1", ConnectionID: "conn1", WorkspaceID: "proj",
		Action: "write_file", PermissionKey: store.PermWrite, Risk: "normal",
		AllowOptions: []string{store.ApprovalAllowOnce, store.ApprovalDeny},
	})
	resp, _ := h.do(t, http.MethodPost, "/api/approvals/decide", map[string]string{
		"id": "apr_1", "decision": store.ApprovalAllowAll,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

// ---------------------------------------------------------------- prefixes

func TestPrefixesAreListedAndRemovable(t *testing.T) {
	h := newPanelHarness(t)
	h.grant(t, "conn1", "proj", store.PermCommand, store.DecisionAsk)
	if _, err := h.store.AddCommandPrefix(context.Background(), "conn1", "proj", "go test"); err != nil {
		t.Fatal(err)
	}

	resp, out := h.do(t, http.MethodGet, "/api/prefixes?connection_id=conn1&workspace_id=proj", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list: %d %v", resp.StatusCode, out)
	}
	list, _ := out["prefixes"].([]any)
	if len(list) != 1 || list[0] != "go test" {
		t.Errorf("prefixes = %v, want [go test]", out["prefixes"])
	}

	resp2, out2 := h.do(t, http.MethodPost, "/api/prefixes/remove", map[string]string{
		"connection_id": "conn1", "workspace_id": "proj", "prefix": "go test",
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("remove: %d %v", resp2.StatusCode, out2)
	}
	after, err := h.store.CommandPrefixes(context.Background(), "conn1", "proj")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 0 {
		t.Errorf("prefixes = %v, want none after removal", after)
	}
}

func TestRemovingAPrefixThatIsNotThere(t *testing.T) {
	h := newPanelHarness(t)
	h.grant(t, "conn1", "proj", store.PermCommand, store.DecisionAsk)
	resp, _ := h.do(t, http.MethodPost, "/api/prefixes/remove", map[string]string{
		"connection_id": "conn1", "workspace_id": "proj", "prefix": "absent",
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

// -------------------------------------------------------------------- jobs

func TestJobsAreListed(t *testing.T) {
	h := newPanelHarness(t)
	if err := h.store.InsertJob(context.Background(), store.Job{
		ID: "job_1", ConnectionID: "conn1", WorkspaceID: "proj",
		Command: "go test ./...", Cwd: ".", Status: store.JobRunning,
		Risk: "safe", LogPath: "x", StartedAt: nowUnix(),
	}); err != nil {
		t.Fatal(err)
	}
	resp, out := h.do(t, http.MethodGet, "/api/jobs", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d %v", resp.StatusCode, out)
	}
	jobs, _ := out["jobs"].([]any)
	if len(jobs) != 1 {
		t.Errorf("jobs = %v, want one", out["jobs"])
	}
}

func TestJobLogRequiresAKnownJob(t *testing.T) {
	h := newPanelHarness(t)
	resp, _ := h.do(t, http.MethodGet, "/api/jobs/log?id=job_absent", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
	resp2, _ := h.do(t, http.MethodGet, "/api/jobs/log", nil)
	if resp2.StatusCode != http.StatusBadRequest {
		t.Errorf("a request with no id: status = %d, want 400", resp2.StatusCode)
	}
}

// A job id is used to build a path, so it must only ever be one the store
// knows.
func TestJobLogRefusesAnUnknownId(t *testing.T) {
	h := newPanelHarness(t)
	for _, id := range []string{"../../etc/passwd", "..\\..\\secret", "job_1/../../x"} {
		resp, _ := h.do(t, http.MethodGet, "/api/jobs/log?id="+id, nil)
		if resp.StatusCode == http.StatusOK {
			t.Errorf("id %q was served", id)
		}
	}
}

func TestJobStopWithoutControlAttached(t *testing.T) {
	h := newPanelHarness(t)
	if err := h.store.InsertJob(context.Background(), store.Job{
		ID: "job_1", ConnectionID: "conn1", WorkspaceID: "proj",
		Command: "go test ./...", Cwd: ".", Status: store.JobRunning,
		Risk: "safe", LogPath: "x", StartedAt: nowUnix(),
	}); err != nil {
		t.Fatal(err)
	}
	// No JobControl is attached in this harness, which is what the bridge
	// looks like before the tool layer is wired in.
	resp, _ := h.do(t, http.MethodPost, "/api/jobs/stop", map[string]string{"id": "job_1"})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
}

// ------------------------------------------------------------------- tasks

func TestTasksAreSavedAndListed(t *testing.T) {
	h := newPanelHarness(t)
	resp, out := h.do(t, http.MethodPost, "/api/tasks", map[string]any{
		"workspace_id": "proj",
		"tasks": []map[string]any{
			{"name": "test", "argv": []string{"go", "test", "./..."}, "description": "runs the tests"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save: %d %v", resp.StatusCode, out)
	}

	resp2, out2 := h.do(t, http.MethodGet, "/api/tasks?workspace_id=proj", nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("list: %d %v", resp2.StatusCode, out2)
	}
	tasks, _ := out2["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %v, want one", out2["tasks"])
	}
	first, _ := tasks[0].(map[string]any)
	if first["name"] != "test" {
		t.Errorf("task = %v", first)
	}
}

func TestSetTasksRefusesAnInvalidRegistry(t *testing.T) {
	h := newPanelHarness(t)
	cases := []map[string]any{
		{"name": "", "argv": []string{"x"}},
		{"name": "a b", "argv": []string{"x"}},
		{"name": "t", "argv": []string{}},
		{"name": "t", "argv": []string{"x", ""}},
		{"name": "t", "argv": []string{"x\x00y"}},
	}
	for _, task := range cases {
		resp, out := h.do(t, http.MethodPost, "/api/tasks", map[string]any{
			"workspace_id": "proj", "tasks": []map[string]any{task},
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%v: status = %d, want 400 (%v)", task, resp.StatusCode, out)
		}
	}
}

func TestSetTasksRefusesAnUnknownWorkspace(t *testing.T) {
	h := newPanelHarness(t)
	resp, _ := h.do(t, http.MethodPost, "/api/tasks", map[string]any{
		"workspace_id": "nope", "tasks": []map[string]any{},
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

// Re-registering a task invalidates what was waiting on the old registry: the
// command that would run is no longer the one the owner approved.
func TestReRegisteringATaskInvalidatesPendingRequests(t *testing.T) {
	h := newPanelHarness(t)
	h.grant(t, "conn1", "proj", store.PermCommand, store.DecisionAsk)
	h.insertApproval(t, store.Approval{
		ID: "apr_t", ConnectionID: "conn1", WorkspaceID: "proj",
		Action: "run_task", PermissionKey: store.PermCommand, Risk: "safe",
		Command: "go test ./...",
	})
	resp, out := h.do(t, http.MethodPost, "/api/tasks", map[string]any{
		"workspace_id": "proj",
		"tasks": []map[string]any{
			{"name": "test", "argv": []string{"go", "test", "-run", "Other"}},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save: %d %v", resp.StatusCode, out)
	}
	a, err := h.store.GetApproval(context.Background(), "apr_t")
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != store.ApprovalStale {
		t.Errorf("the pending request is %q, want %q", a.Status, store.ApprovalStale)
	}
}

// ------------------------------------------------------- authentication

// Every M4 route needs a session. A request without one must not reach the
// handler.
func TestEveryM4RouteRequiresASession(t *testing.T) {
	h := newPanelHarness(t)
	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/jobs"},
		{http.MethodGet, "/api/jobs/log?id=job_1"},
		{http.MethodPost, "/api/jobs/stop"},
		{http.MethodGet, "/api/tasks?workspace_id=proj"},
		{http.MethodPost, "/api/tasks"},
		{http.MethodGet, "/api/prefixes?connection_id=c&workspace_id=proj"},
		{http.MethodPost, "/api/prefixes/remove"},
		{http.MethodGet, "/api/approvals"},
		{http.MethodPost, "/api/approvals/decide"},
		{http.MethodPost, "/api/policies/grant"},
	}
	for _, r := range routes {
		resp := h.raw(t, r.method, r.path)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without a session: status = %d, want 401",
				r.method, r.path, resp.StatusCode)
		}
	}
}

// A write without the CSRF token is refused, so a cross-site page cannot act
// even with a stolen cookie.
func TestAWriteWithoutACSRFTokenIsRefused(t *testing.T) {
	h := newPanelHarness(t)
	body := `{"workspace_id":"proj","tasks":[]}`
	req, err := http.NewRequest(http.MethodPost, h.http.URL+"/api/tasks", bytesReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: h.token})
	req.Header.Set("Origin", h.http.URL)
	// No CSRF header.
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
}

// A write from another origin is refused even with a valid session and token.
func TestAWriteFromAnotherOriginIsRefused(t *testing.T) {
	h := newPanelHarness(t)
	req, err := http.NewRequest(http.MethodPost, h.http.URL+"/api/tasks",
		bytesReader(`{"workspace_id":"proj","tasks":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: h.token})
	req.Header.Set(csrfHeader, h.csrf)
	req.Header.Set("Origin", "https://evil.example")
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
}

// A request that arrived through the tunnel is treated as public, whatever
// the socket peer says.
func TestAProxiedRequestIsTreatedAsPublic(t *testing.T) {
	h := newPanelHarness(t)
	req, err := http.NewRequest(http.MethodGet, h.http.URL+"/api/jobs", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: h.token})
	req.Header.Set("CF-Connecting-IP", "203.0.113.7")
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
}

// ---------------------------------------------------------------- job control

// fakeJobControl records what the panel asked the tool layer to do.
type fakeJobControl struct {
	mu       sync.Mutex
	stopped  []string
	forgot   []string
	stopJobs int
}

func (f *fakeJobControl) StopJob(id, reason string) error { return nil }

func (f *fakeJobControl) StopJobsForConnection(connectionID, reason string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, connectionID)
	return f.stopJobs
}

func (f *fakeJobControl) StopJobsForWorkspace(connectionID, workspaceID, reason string) int {
	return 0
}

func (f *fakeJobControl) JobLogTail(id string, tailBytes int64) (string, string, int64, int64, error) {
	return "", "", 0, 0, nil
}

func (f *fakeJobControl) ForgetConnection(connectionID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forgot = append(f.forgot, connectionID)
}

func (f *fakeJobControl) forgotten() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.forgot...)
}

// Revoking a connection has to clear everything the tool layer remembers about
// it, including the loop guard's count.
//
// The count could not be inherited in practice — a connection id comes from a
// random refresh token, so a later pairing gets a new one — but the guard is
// the only per-connection state revocation does not otherwise clear, and an
// entry that outlives its identity is state held for nobody. The correctness
// review found `forget` had no caller in production code at all: its only test
// called the function directly, which is the same blind spot M4's review
// recorded for four other guards.
func TestRevokingAConnectionForgetsItsLoopState(t *testing.T) {
	h := newPanelHarness(t)
	ctl := &fakeJobControl{}
	h.srv.SetJobControl(ctl)

	resp, _ := h.do(t, http.MethodPost, "/api/connections/revoke", map[string]string{
		"connection_id": "conn1",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	got := ctl.forgotten()
	if len(got) != 1 || got[0] != "conn1" {
		t.Errorf("forgotten = %v, want [conn1]", got)
	}
}
