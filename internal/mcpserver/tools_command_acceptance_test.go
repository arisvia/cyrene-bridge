package mcpserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
)

// M4's acceptance criterion, against a real `go test ./...` in a real module:
// stop_command ends the run, and nothing it started is left behind.
//
// The module is built in a temporary directory, so the test carries its own
// fixture rather than depending on anything outside the repository.
func TestGoTestIsStoppedCleanlyWithNothingLeftBehind(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles and runs a real module; skipped in short mode")
	}
	// The Go toolchain is a build prerequisite for this repository — `go test`
	// is running it — so its absence is a failure rather than a reason to skip.
	// Skipping here would let the acceptance criterion pass silently in an
	// environment that never exercised it.
	//
	// The command is run through a shell, so it names `go` and lets the shell
	// find it on PATH. Passing an absolute path would put a space-bearing path
	// into a shell string, which cmd.exe splits unless it is quoted — a
	// fragility of the shell rather than of the bridge.
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatalf("go is not on PATH, so the acceptance criterion cannot be exercised: %v", err)
	}

	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)

	// A module whose test spawns a child of its own, so there are three
	// generations below the bridge: go test -> the test binary -> the child.
	// The child records its pid and keeps writing, which is what makes a
	// leftover visible rather than merely likely.
	modDir := t.TempDir()
	mustWrite(t, filepath.Join(modDir, "go.mod"), "module accmod\n\ngo 1.27.4\n")
	mustWrite(t, filepath.Join(modDir, "acc_test.go"), spawnerTest)

	if err := h.store.AddWorkspace(context.Background(), "acc", modDir, false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.GrantPermission(context.Background(), "conn1", "acc",
		store.PermCommand, store.DecisionAllow); err != nil {
		t.Fatal(err)
	}
	beat := filepath.Join(modDir, "beat")
	pidFile := filepath.Join(modDir, "child.pid")

	// The baseline is taken before the job starts, because this test is itself
	// running under a `go test` process that must not be counted as a leftover.
	baseline := countBuildProcesses()

	res := call(t, h.client, "run_command", map[string]any{
		"project": "acc", "command": "go test ./...", "background": true,
	})
	p := payload(t, res)
	if p["status"] != "running" {
		t.Fatalf("the command did not start: %s", payloadText(res))
	}
	jobID := fmt.Sprint(p["job_id"])

	// Wait for the grandchild's pid, so there is a real tree to end.
	childPID := 0
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && n > 0 {
				childPID = n
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if childPID == 0 {
		st := call(t, h.client, "command_status", map[string]any{"job_id": jobID})
		t.Fatalf("the test's child never started: %s", payloadText(st))
	}
	if !processAlive(childPID) {
		t.Fatalf("the recorded pid %d is not alive", childPID)
	}
	t.Logf("grandchild pid %d alive; build processes %d -> %d", childPID, baseline, countBuildProcesses())

	stop := call(t, h.client, "stop_command", map[string]any{"job_id": jobID})
	if stop.IsError {
		t.Fatalf("stop_command failed: %s", payloadText(stop))
	}
	if sp := payload(t, stop); sp["status"] != "stopped" {
		t.Errorf("status = %v, want stopped", sp["status"])
	}

	// The grandchild must be gone.
	gone := time.Now().Add(20 * time.Second)
	for time.Now().Before(gone) && processAlive(childPID) {
		time.Sleep(250 * time.Millisecond)
	}
	if processAlive(childPID) {
		t.Errorf("the grandchild %d was left running after stop_command", childPID)
	}
	// Nothing may still be writing the marker file.
	if stillWriting(t, beat, 10*time.Second) {
		t.Error("something is still writing after stop_command: a process was left behind")
	}
	// No build process may remain beyond the one running this test.
	after := countBuildProcesses()
	if after > baseline {
		t.Errorf("%d build processes were left behind after stop_command (baseline %d)",
			after-baseline, baseline)
	}

	j, err := h.store.GetJob(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.JobStopped {
		t.Errorf("the stored row says %q, want stopped", j.Status)
	}
}

// spawnerTest is the fixture module's only test. It writes into the module
// directory rather than reading an environment variable, because the bridge
// hands a command a fixed, minimal environment on purpose — a fixture that
// depended on a variable would silently skip instead of running.
const spawnerTest = `package accmod

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestSpawnsAChild(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "beat"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var cmd *exec.Cmd
	if os.PathSeparator == '\\' {
		cmd = exec.Command("cmd", "/c", "ping -n 120 127.0.0.1 >nul")
	} else {
		cmd = exec.Command("sleep", "120")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "child.pid"),
		[]byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1200; i++ {
		f.WriteString("x\n")
		_ = f.Sync()
		time.Sleep(50 * time.Millisecond)
	}
	_ = cmd.Wait()
}
`

// stillWriting reports whether the file keeps growing within the window.
func stillWriting(t *testing.T, path string, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	var last int64
	quietSince := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		var cur int64
		if info, err := os.Stat(path); err == nil {
			cur = info.Size()
		}
		if cur != last {
			last = cur
			quietSince = time.Now()
			continue
		}
		if time.Since(quietSince) >= time.Second {
			return false
		}
	}
	return true
}

// buildProcessNames are the processes a go test run leaves behind: the go tool
// itself, the compiler and linker it drives, and the test binaries.
var buildProcessNames = map[string]bool{
	"go": true, "compile": true, "link": true, "vet": true, "accmod.test": true,
}

// countBuildProcesses counts the processes a go test run leaves behind.
//
// It reads the process table rather than shelling out to tasklist, so it works
// on every platform and does not silently return 0 when an external command
// is missing — which would make "nothing was left behind" always true.
func countBuildProcesses() int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		// Not Linux: fall back to the platform's own listing.
		return countBuildProcessesFallback()
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err != nil {
			continue
		}
		name := strings.TrimSuffix(strings.TrimSpace(string(raw)), ".exe")
		if buildProcessNames[name] {
			n++
		}
	}
	return n
}

func countBuildProcessesFallback() int {
	out, err := exec.Command("tasklist", "/fo", "csv", "/nh").Output()
	if err != nil {
		// The listing is unavailable, so the count cannot be trusted. Reporting
		// a failure is better than reporting zero, which would make the
		// "nothing was left behind" assertion pass whatever happened.
		panic("the process list could not be read: " + err.Error())
	}
	n := 0
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if line == "" || !strings.HasPrefix(line, `"`) {
			continue
		}
		end := strings.Index(line[1:], `"`)
		if end < 0 {
			continue
		}
		name := strings.TrimSuffix(line[1:1+end], ".exe")
		if buildProcessNames[name] {
			n++
		}
	}
	return n
}
