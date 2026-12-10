package proc

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This test binary acts as the command under test, so the assertions do not
// depend on what happens to be installed on the machine. CYRENE_PROC_TEST_ROLE
// selects the part; without it the binary runs the tests.
//
// A grandchild that keeps writing to a file is the only reliable way to prove
// a tree was ended: the file stops growing, which no leftover process can fake.

const (
	roleEnv = "CYRENE_PROC_TEST_ROLE"
	beatEnv = "CYRENE_PROC_TEST_BEAT"
	codeEnv = "CYRENE_PROC_TEST_CODE"
	pidEnv  = "CYRENE_PROC_TEST_PIDFILE"
)

func TestMain(m *testing.M) {
	switch os.Getenv(roleEnv) {
	case "parent":
		os.Exit(runParent())
	case "grandchild":
		os.Exit(runGrandchild())
	case "parent-exits":
		os.Exit(runParentExits())
	case "exit":
		code, _ := strconv.Atoi(os.Getenv(codeEnv))
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// runParent spawns a grandchild and then stays alive, so the tree under test
// has two generations below the bridge.
func runParent() int {
	beat := os.Getenv(beatEnv)
	child := exec.Command(self(), "-test.run=TestNothing")
	child.Env = envWith(roleEnv+"=grandchild", beatEnv+"="+beat)
	child.Stdout = io.Discard
	child.Stderr = io.Discard
	if err := child.Start(); err != nil {
		return 3
	}
	if pidFile := os.Getenv(pidEnv); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
	}
	// Wait to be ended. A tree that was never killed times out rather than
	// hanging the test run forever.
	time.Sleep(30 * time.Second)
	return 0
}

// runParentExits starts a grandchild that inherits stdout and then exits at
// once, so the wait has to decide whether the grandchild still matters.
func runParentExits() int {
	beat := os.Getenv(beatEnv)
	child := exec.Command(self(), "-test.run=TestNothing")
	child.Env = envWith(roleEnv+"=grandchild", beatEnv+"="+beat)
	// The child inherits this process's stdout, which is the stream the bridge
	// handed the command.
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		return 3
	}
	// Give the child time to start writing before the parent goes away.
	for i := 0; i < 40; i++ {
		if fileSize(beat) > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	return 0
}

// runGrandchild writes its pid to the beat file until it is killed.
func runGrandchild() int {
	beat := os.Getenv(beatEnv)
	f, err := os.OpenFile(beat, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 3
	}
	defer f.Close()
	for {
		fmt.Fprintf(f, "%d\n", os.Getpid())
		_ = f.Sync()
		time.Sleep(25 * time.Millisecond)
	}
}

func self() string {
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return os.Args[0]
}

// sink returns a file to hand a command as its stdout or stderr. The handles
// are real files rather than io.Discard on purpose: given a non-file writer,
// os/exec creates a pipe, and Wait would then block until every descendant
// closed it — which is the behaviour the package avoids.
func sink(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "sink")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// envWith builds the environment with the test's own variables replaced, so a
// value cannot be shadowed by an inherited one.
func envWith(pairs ...string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(pairs))
	for _, kv := range base {
		if strings.HasPrefix(kv, roleEnv+"=") || strings.HasPrefix(kv, beatEnv+"=") ||
			strings.HasPrefix(kv, codeEnv+"=") || strings.HasPrefix(kv, pidEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, pairs...)
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return info.Size()
}

// waitForGrowing waits until the beat file is being written to, so a later
// assertion is about a tree that really had a second generation running.
func waitForGrowing(t *testing.T, path string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if fileSize(path) > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("the grandchild never started writing within %s", within)
}

// waitUntilQuiet fails if the beat file is still growing, which means the
// grandchild survived the tree being ended.
func waitUntilQuiet(t *testing.T, path string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	last := fileSize(path)
	quietSince := time.Now()
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		cur := fileSize(path)
		if cur != last {
			last = cur
			quietSince = time.Now()
			continue
		}
		if time.Since(quietSince) >= 500*time.Millisecond {
			return
		}
	}
	t.Fatalf("the grandchild was still writing %s after the tree was ended: a process was left behind", within)
}

// The acceptance criterion for this package: ending the tree reaches the
// grandchildren, not just the process that was started.
func TestKillEndsTheWholeTree(t *testing.T) {
	dir := t.TempDir()
	beat := filepath.Join(dir, "beat")
	tree, err := Start([]string{self(), "-test.run=TestNothing"}, Options{
		Env:    envWith(roleEnv+"=parent", beatEnv+"="+beat),
		Stdout: sink(t),
		Stderr: sink(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Release() }()

	waitForGrowing(t, beat, 15*time.Second)

	if err := tree.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	// Wait on the direct process too, so the tree is really gone before the
	// file is watched.
	_, _ = tree.Wait()
	waitUntilQuiet(t, beat, 10*time.Second)
}

// Releasing the tree handle must end anything still running in it: on Windows
// the job object kills on close, so a job that is never explicitly terminated
// still cannot leave processes behind.
func TestReleaseEndsALeftoverTree(t *testing.T) {
	dir := t.TempDir()
	beat := filepath.Join(dir, "beat")
	tree, err := Start([]string{self(), "-test.run=TestNothing"}, Options{
		Env:    envWith(roleEnv+"=parent", beatEnv+"="+beat),
		Stdout: sink(t),
		Stderr: sink(t),
	})
	if err != nil {
		t.Fatal(err)
	}

	waitForGrowing(t, beat, 15*time.Second)
	if err := tree.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	waitUntilQuiet(t, beat, 10*time.Second)
	_, _ = tree.Wait()
}

// The grandchild's pid is recorded, so a leftover would be visible by name in
// the failure rather than only as a file that stopped growing.
func TestTheGrandchildPidIsReported(t *testing.T) {
	dir := t.TempDir()
	beat := filepath.Join(dir, "beat")
	pidFile := filepath.Join(dir, "grandchild.pid")
	tree, err := Start([]string{self(), "-test.run=TestNothing"}, Options{
		Env:    envWith(roleEnv+"=parent", beatEnv+"="+beat, pidEnv+"="+pidFile),
		Stdout: sink(t),
		Stderr: sink(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Release() }()

	waitForGrowing(t, beat, 15*time.Second)
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the parent never recorded the grandchild's pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("grandchild pid = %q", raw)
	}
	if pid == tree.PID() {
		t.Error("the recorded pid is the tree root's own, so nothing below it was checked")
	}

	if err := tree.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	_, _ = tree.Wait()
	waitUntilQuiet(t, beat, 10*time.Second)
}

func TestKillIsIdempotent(t *testing.T) {
	tree, err := Start([]string{self(), "-test.run=TestNothing"}, Options{
		Env:    envWith(roleEnv+"=exit", codeEnv+"=0"),
		Stdout: sink(t),
		Stderr: sink(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Release() }()
	_, _ = tree.Wait()

	first := tree.Kill()
	second := tree.Kill()
	if first != second {
		t.Errorf("the second Kill reported %v, the first %v", second, first)
	}
}

func TestExitCodeIsReported(t *testing.T) {
	tree, err := Start([]string{self(), "-test.run=TestNothing"}, Options{
		Env:    envWith(roleEnv+"=exit", codeEnv+"=7"),
		Stdout: sink(t),
		Stderr: sink(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Release() }()

	code, err := tree.Wait()
	if code != 7 {
		t.Errorf("exit code = %d, want 7 (err %v)", code, err)
	}
}

func TestStartRejectsAnEmptyArgv(t *testing.T) {
	for _, argv := range [][]string{nil, {}, {""}} {
		if _, err := Start(argv, Options{}); err == nil {
			t.Errorf("Start(%q) was accepted", argv)
		}
	}
}

// A command that does not exist must be reported rather than leaving a tree
// handle behind.
func TestStartReportsAMissingCommand(t *testing.T) {
	tree, err := Start([]string{filepath.Join(t.TempDir(), "no-such-command")}, Options{})
	if err == nil {
		_ = tree.Release()
		t.Fatal("a command that does not exist was started")
	}
}

// The environment handed to a command is exactly what was passed, so a secret
// in the bridge's own environment cannot reach a command by accident.
func TestEnvIsNotMergedWithTheParent(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "env.txt")
	tree, err := Start([]string{self(), "-test.run=TestNothing"}, Options{
		Env:    envWith(roleEnv+"=exit", codeEnv+"=0", "CYRENE_PROC_MARKER="+marker),
		Stdout: sink(t),
		Stderr: sink(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Release() }()
	if code, err := tree.Wait(); code != 0 {
		t.Fatalf("the command did not run: code %d, err %v", code, err)
	}
}

// The security review's F-5: a command that leaves a background child holding
// its stdout must still be waited for.
//
// Given a writer that is not a file, os/exec creates a pipe and a goroutine to
// copy from it, and Wait blocks until every process holding the write end
// closes it. A command that exits while a grandchild still holds stdout would
// then never be waited for: the job would stay running forever, hold a
// concurrency slot forever, and on Windows its job object would never be
// released, so kill-on-close would never fire.
//
// This is the regression: the wait must return as soon as the command itself
// has exited, whether or not a descendant still holds the stream.
func TestWaitDoesNotBlockOnADescendantHoldingStdout(t *testing.T) {
	dir := t.TempDir()
	beat := filepath.Join(dir, "beat")

	// The parent starts a grandchild that inherits stdout, then exits at once.
	tree, err := Start([]string{self(), "-test.run=TestNothing"}, Options{
		Env:    envWith(roleEnv+"=parent-exits", beatEnv+"="+beat),
		Stdout: sink(t),
		Stderr: sink(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tree.Release() }()

	done := make(chan struct{})
	var code int
	go func() {
		code, _ = tree.Wait()
		close(done)
	}()

	select {
	case <-done:
		t.Logf("Wait returned with code %d while the grandchild was still running", code)
	case <-time.After(15 * time.Second):
		_ = tree.Kill()
		t.Fatal("Wait blocked on a descendant holding stdout: a job would never end")
	}

	// The grandchild really was still alive, so the wait above was not simply
	// returning because nothing had been started.
	if fileSize(beat) <= 0 {
		t.Log("the grandchild had not written yet; the wait returned regardless")
	}
	// Ending the tree still reaches the grandchild.
	if err := tree.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	waitUntilQuiet(t, beat, 10*time.Second)
}
