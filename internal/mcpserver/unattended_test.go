package mcpserver

import (
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
)

func TestExecutionModeTTLExpiryAndCircuitBreaker(t *testing.T) {
	h, pub := newCommandHarness(t)
	now := time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC)
	h.srv.nowFn = func() time.Time { return now }

	mode, until := h.srv.ExecutionMode()
	if mode != ModeStandard || until != 0 {
		t.Fatalf("initial mode = (%q, %d), want (standard, 0)", mode, until)
	}

	// Entering unattended mode sets a bounded TTL and keeps SOTAMode() true.
	mode, until = h.srv.SetExecutionMode(ModeUnattended, 2*time.Hour)
	if mode != ModeUnattended || until != now.Add(2*time.Hour).Unix() {
		t.Fatalf("SetExecutionMode = (%q, %d), want (unattended, %d)", mode, until, now.Add(2*time.Hour).Unix())
	}
	if !h.srv.SOTAMode() || !h.srv.UnattendedMode() {
		t.Fatal("expected both SOTAMode and UnattendedMode to be true")
	}

	// Advancing past TTL auto-reverts to standard and publishes an expiry event.
	now = now.Add(2*time.Hour + time.Minute)
	mode, until = h.srv.ExecutionMode()
	if mode != ModeStandard || until != 0 {
		t.Fatalf("after expiry = (%q, %d), want (standard, 0)", mode, until)
	}
	if pub.count("execution_mode") != 1 {
		t.Fatalf("expected 1 execution_mode expiry event, got %d", pub.count("execution_mode"))
	}

	// Circuit breaker trips after MaxUnattendedFailures consecutive failures.
	h.srv.SetExecutionMode(ModeUnattended, 2*time.Hour)
	for i := 0; i < MaxUnattendedFailures-1; i++ {
		if tripped, _ := h.srv.recordUnattendedCommand(true); tripped {
			t.Fatalf("circuit breaker tripped early at failure %d", i+1)
		}
	}
	tripped, reason := h.srv.recordUnattendedCommand(true)
	if !tripped || reason == "" {
		t.Fatalf("expected circuit breaker to trip on failure %d", MaxUnattendedFailures)
	}
	if h.srv.UnattendedMode() {
		t.Fatal("unattended mode should be disabled after circuit breaker trips")
	}
}

func TestUnattendedCommandGuardrails(t *testing.T) {
	h, pub := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)

	h.srv.SetExecutionMode(ModeUnattended, 2*time.Hour)

	// Local compound commands auto-run in unattended mode without approval.
	compoundRes := call(t, h.client, "run_command", map[string]any{
		"project": "proj",
		"command": "echo a && echo b",
	})
	if compoundRes.IsError {
		t.Fatalf("compound command returned error: %s", payloadText(compoundRes))
	}
	if p := payload(t, compoundRes); p["status"] == "pending" {
		t.Fatalf("compound command should auto-run in unattended mode, got pending: %v", p)
	}

	// Non-agent/* and force git pushes must STILL require approval (Scheme A).
	for _, cmd := range []string{
		"git push origin main",
		"git push --force origin agent/x",
	} {
		res := call(t, h.client, "run_command", map[string]any{
			"project": "proj",
			"command": cmd,
		})
		if res.IsError {
			t.Fatalf("command %q returned error: %s", cmd, payloadText(res))
		}
		p := payload(t, res)
		if p["status"] != "pending" {
			t.Errorf("command %q status = %v, want pending", cmd, p["status"])
		}
	}

	// git_exec push to main must STILL require approval in unattended mode.
	grantPerm(t, h, "conn1", store.PermPush, store.DecisionAsk)
	gitPushRes := call(t, h.client, "git_exec", map[string]any{
		"project": "proj",
		"args":    []string{"push", "origin", "main"},
	})
	if gitPushRes.IsError {
		t.Fatalf("git_exec push returned error: %s", payloadText(gitPushRes))
	}
	if p := payload(t, gitPushRes); p["status"] != "pending" {
		t.Errorf("git_exec push main status = %v, want pending", p["status"])
	}
	if pub.count("approval") != 3 {
		t.Errorf("approval count = %d, want 3", pub.count("approval"))
	}
}
