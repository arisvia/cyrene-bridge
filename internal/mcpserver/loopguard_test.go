package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The third identical call is refused, and the handler never ran: a loop must
// not produce a third card, a third file or a third process.
func TestARepeatedCallIsRefusedBeforeItRuns(t *testing.T) {
	h, pub := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	marker := filepath.Join(h.root, "written.txt")
	args := map[string]any{
		"project": "proj", "path": "written.txt", "content": "x\n", "overwrite": true,
	}
	for i := range loopThreshold - 1 {
		res := call(t, h.client, "write_file", args)
		if res.IsError {
			t.Fatalf("call %d was refused: %s", i+1, payloadText(res))
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("call %d did not run: %v", i+1, err)
		}
		// Each of the allowed calls really did run.
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	}

	res := call(t, h.client, "write_file", args)
	if !res.IsError {
		t.Fatal("the third identical call was carried out")
	}
	p := payload(t, res)
	if p["status"] != "loop_detected" {
		t.Errorf("status = %v, want loop_detected", p["status"])
	}
	if fmt.Sprint(p["repeats"]) != fmt.Sprint(loopThreshold) {
		t.Errorf("repeats = %v, want %d", p["repeats"], loopThreshold)
	}
	if p["next_step"] == nil || !strings.Contains(fmt.Sprint(p["next_step"]), "approval_status") {
		t.Errorf("the refusal does not say how to collect a pending answer: %v", p["next_step"])
	}
	// The refused call wrote nothing: the file is absent, because the allowed
	// calls removed it and the refused one did not recreate it.
	if _, err := os.Stat(marker); err == nil {
		t.Error("the refused call ran its handler")
	}
	if pub.count("approval") != 0 {
		t.Errorf("the loop produced %d approval cards, want 0", pub.count("approval"))
	}
}

// A loop must not be able to stack approval cards either.
func TestALoopDoesNotStackApprovalCards(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	args := map[string]any{"project": "proj", "path": "asked.txt", "content": "x\n"}
	for range loopThreshold + 2 {
		call(t, h.client, "write_file", args)
	}
	pending, err := h.store.CountPendingForConnection(context.Background(), "conn1")
	if err != nil {
		t.Fatal(err)
	}
	if pending >= loopThreshold {
		t.Errorf("the loop created %d pending requests; the guard should cap it below %d",
			pending, loopThreshold)
	}
	if pending == 0 {
		t.Error("the guard blocked the first call, so the loop never got to be a loop")
	}
}

// A different call resets the count: two reads and a write and two reads is
// work, not a loop.
func TestADifferentCallResetsTheCount(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)

	readArgs := map[string]any{"project": "proj", "path": "README.md"}
	statusArgs := map[string]any{"project": "proj", "path": "src/main.go"}
	for range 6 {
		if res := call(t, h.client, "read_file", readArgs); res.IsError {
			t.Fatalf("an interleaved read was refused: %s", payloadText(res))
		}
		if res := call(t, h.client, "read_file", statusArgs); res.IsError {
			t.Fatalf("the alternating read was refused: %s", payloadText(res))
		}
	}
}

// The same arguments spelled differently are still the same call: a loop that
// reformats between attempts must not slip past a byte comparison.
func TestTheSameCallSpelledDifferentlyIsStillALoop(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)

	// Key order differs between the two spellings.
	if res := call(t, h.client, "read_file", map[string]any{"project": "proj", "path": "README.md"}); res.IsError {
		t.Fatalf("the first call was refused: %s", payloadText(res))
	}
	if res := call(t, h.client, "read_file", map[string]any{"path": "README.md", "project": "proj"}); res.IsError {
		t.Fatalf("the second call was refused: %s", payloadText(res))
	}
	res := call(t, h.client, "read_file", map[string]any{"project": "proj", "path": "README.md"})
	if p := payload(t, res); p["status"] != "loop_detected" {
		t.Errorf("status = %v, want loop_detected: re-ordered keys must not reset the count", p["status"])
	}
}

// Different arguments to the same tool are different calls.
func TestDifferentArgumentsAreNotALoop(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)

	// The fixture's README.md is one line, so reading past it would fail for a
	// reason that has nothing to do with the guard. A file with enough lines
	// makes every range below a real, successful read.
	many := strings.Repeat("line\n", 40)
	mustWrite(t, filepath.Join(h.root, "many.txt"), many)

	for i := range 8 {
		args := map[string]any{
			"project": "proj", "path": "many.txt",
			"start_line": i + 1, "end_line": i + 1,
		}
		res := call(t, h.client, "read_file", args)
		if p := payload(t, res); p["status"] == "loop_detected" {
			t.Fatalf("a distinct call was refused as a loop: %s", payloadText(res))
		}
		if res.IsError {
			t.Fatalf("the fixture made read %d fail: %s", i+1, payloadText(res))
		}
	}
}

// ------------------------------------------------------------------- polling

// approval_status is called repeatedly with the same request_id by design: the
// model is told to do exactly that while it waits for the owner. Blocking it
// would strand the work the guard exists to protect.
func TestPollingForAnApprovalIsNotALoop(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAsk)

	asked := call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "asked.txt", "content": "x\n",
	})
	id := fmt.Sprint(payload(t, asked)["request_id"])

	for i := range loopThreshold + 5 {
		res := call(t, h.client, "approval_status", map[string]any{"request_id": id})
		if p := payload(t, res); p["status"] == "loop_detected" {
			t.Fatalf("approval_status poll %d was refused as a loop", i+1)
		}
	}
}

// command_status is the same kind of wait, for a job rather than a decision.
func TestPollingAJobIsNotALoop(t *testing.T) {
	h, _ := newCommandHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)
	grantCommand(t, h, "conn1", store.DecisionAllow)

	started := call(t, h.client, "run_command", map[string]any{
		"project": "proj", "command": sleepCommand(30), "background": true,
	})
	jobID := fmt.Sprint(payload(t, started)["job_id"])
	t.Cleanup(func() { _ = h.srv.StopJob(jobID, "test cleanup") })

	for i := range loopThreshold + 5 {
		res := call(t, h.client, "command_status", map[string]any{"job_id": jobID})
		if p := payload(t, res); p["status"] == "loop_detected" {
			t.Fatalf("command_status poll %d was refused as a loop", i+1)
		}
	}
}

// The exemption is per tool name, not "any tool that looks like a poll": a
// read loop is still a loop.
func TestAnOrdinaryToolIsStillGuarded(t *testing.T) {
	if !pollTools["approval_status"] || !pollTools["command_status"] {
		t.Fatal("the polling exemption is missing a tool that needs it")
	}
	if pollTools["read_file"] || pollTools["write_file"] || pollTools["run_command"] {
		t.Error("a tool that is not a poll is exempted")
	}
}

// --------------------------------------------------------------- connections

// One connection's repetition must not count against another's, and one
// connection must not be able to trip another.
func TestConnectionsAreCountedSeparately(t *testing.T) {
	h, _ := newWriteHarness(t)
	for _, c := range []string{"conn1", "conn2"} {
		grantPerm(t, h, c, store.PermRead, store.DecisionAllow)
	}
	other := h.as(t, "conn2")

	args := map[string]any{"project": "proj", "path": "README.md"}
	for range loopThreshold - 1 {
		call(t, h.client, "read_file", args)
	}
	// The second connection has not made the call yet, so it must be allowed.
	if res := call(t, other, "read_file", args); res.IsError {
		t.Fatalf("the second connection was refused for the first one's repetition: %s", payloadText(res))
	}
	// The first one has, so it is refused.
	if res := call(t, h.client, "read_file", args); !res.IsError {
		t.Error("the first connection's loop was not detected")
	}
}

// -------------------------------------------------------------- fingerprint

// The digest is stable across key order and whitespace, and different for
// different calls. A guard that hashed raw bytes would miss the first.
func TestTheFingerprintIgnoresSpelling(t *testing.T) {
	a := loopFingerprint("read_file", json.RawMessage(`{"project":"proj","path":"a.go"}`))
	b := loopFingerprint("read_file", json.RawMessage(`{"path":"a.go","project":"proj"}`))
	if a != b {
		t.Error("re-ordered keys produced a different fingerprint")
	}

	c := loopFingerprint("read_file", json.RawMessage(`{"project":"proj","path":"b.go"}`))
	if a == c {
		t.Error("different arguments produced the same fingerprint")
	}
	d := loopFingerprint("write_file", json.RawMessage(`{"project":"proj","path":"a.go"}`))
	if a == d {
		t.Error("a different tool produced the same fingerprint")
	}
}

// The tool name is length-separated from the arguments, so a name that is a
// prefix of another cannot collide.
func TestTheFingerprintSeparatesNameFromArguments(t *testing.T) {
	a := loopFingerprint("ab", json.RawMessage(`"c"`))
	b := loopFingerprint("a", json.RawMessage(`"bc"`))
	if a == b {
		t.Error("a tool name and its arguments bled into one another")
	}
}

// Arguments that are not JSON still match themselves.
func TestMalformedArgumentsStillMatchThemselves(t *testing.T) {
	raw := json.RawMessage(`{not json`)
	a := loopFingerprint("read_file", raw)
	b := loopFingerprint("read_file", raw)
	if a != b {
		t.Error("unparseable arguments did not match themselves")
	}
}

// ------------------------------------------------------------------- memory

// whole file, and keeping it would hold file contents in memory for no reason.
//
// Two things make this check able to fail. The walk goes through reflection
// rather than json.Marshal, because an unexported field is not serialised and
// marshalling the entry would report nothing stored even when a field held the
// arguments. And the call goes through the real middleware rather than
// observe() directly, because a field that is only filled on the middleware
// path would stay nil when the guard is driven by hand.
func TestTheGuardStoresNoArguments(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	secret := "LOOP-SECRET-MARKER"
	call(t, h.client, "write_file", map[string]any{
		"project": "proj", "path": "x.txt", "content": secret + "\n", "overwrite": true,
	})
	// The marker really reached the guard's argument path, or the walk below
	// proves nothing.
	if len(h.srv.loops.entries) == 0 {
		t.Fatal("the guard recorded nothing, so there is nothing to inspect")
	}
	g := h.srv.loops

	var walk func(v reflect.Value, path string)
	walk = func(v reflect.Value, path string) {
		switch v.Kind() {
		case reflect.String:
			if strings.Contains(v.String(), secret) {
				t.Errorf("%s carries the arguments: %q", path, v.String())
			}
		case reflect.Slice, reflect.Array:
			// Arrays as well as slices: loopEntry already has a [32]byte field,
			// so an implementation that stored the arguments in a fixed array
			// would have walked straight past a slice-only check. Bytes on an
			// array are readable only when it is addressable, which a field
			// reached through a pointer is.
			if v.Type().Elem().Kind() == reflect.Uint8 {
				if v.CanAddr() {
					if strings.Contains(string(v.Bytes()), secret) {
						t.Errorf("%s carries the arguments: %q", path, v.Bytes())
					}
					return
				}
				// Not addressable: read it element by element instead.
				var b strings.Builder
				for i := range v.Len() {
					b.WriteByte(byte(v.Index(i).Uint()))
				}
				if strings.Contains(b.String(), secret) {
					t.Errorf("%s carries the arguments: %q", path, b.String())
				}
				return
			}
			for i := range v.Len() {
				walk(v.Index(i), fmt.Sprintf("%s[%d]", path, i))
			}
		case reflect.Struct:
			for i := range v.NumField() {
				walk(v.Field(i), path+"."+v.Type().Field(i).Name)
			}
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				walk(v.Elem(), path)
			}
		case reflect.Map:
			for _, k := range v.MapKeys() {
				// The key is read by its own kind, not through Interface():
				// a map reached through an unexported field cannot be boxed,
				// and this walk is specifically looking at unexported fields.
				key := ""
				if k.Kind() == reflect.String {
					key = k.String()
				} else {
					key = fmt.Sprint(k.Int())
				}
				walk(v.MapIndex(k), path+"["+key+"]")
			}
		}
	}
	walk(reflect.ValueOf(g), "guard")
}

// The per-connection table is bounded, so a bridge that runs for months does
// not accumulate an entry per connection ever seen.
//
// The second assertion checks the eviction order rather than "the newest
// survived": the connection being observed is written after the eviction runs,
// so it can never be evicted and an assertion about it cannot fail. What the
// policy actually promises is that the least recently used entry goes.
func TestTheGuardTableIsBounded(t *testing.T) {
	g := newLoopGuard()
	now := time.Now()
	g.now = func() time.Time { return now }

	// Fill the table, oldest first, so the order is known.
	for i := range maxLoopEntries {
		now = now.Add(time.Second)
		g.observe(fmt.Sprintf("conn%d", i), [32]byte{byte(i)})
	}
	if len(g.entries) != maxLoopEntries {
		t.Fatalf("%d entries, want %d", len(g.entries), maxLoopEntries)
	}

	// One more arrives: the table stays at the ceiling, and the oldest entry —
	// conn0, untouched since the first insert — is the one that goes.
	now = now.Add(time.Second)
	g.observe("newcomer", [32]byte{0xFF})
	if len(g.entries) != maxLoopEntries {
		t.Errorf("%d entries, want the ceiling of %d", len(g.entries), maxLoopEntries)
	}
	if _, ok := g.entries["conn0"]; ok {
		t.Error("the least recently used entry survived while a newer one was evicted")
	}
	if _, ok := g.entries["conn1"]; !ok {
		t.Error("a more recent entry was evicted in place of the oldest")
	}
	if _, ok := g.entries["newcomer"]; !ok {
		t.Error("the connection that just arrived was not recorded")
	}
}

// An entry untouched for longer than the idle window is dropped.
//
// Prune is called directly rather than reached by filling the table. Pruning
// inside observe only happens when the table is full, so a test that filled it
// was measuring the table size: the correctness review found that removing the
// prune entirely left that test green.
func TestIdleEntriesArePruned(t *testing.T) {
	g := newLoopGuard()
	now := time.Now()
	g.now = func() time.Time { return now }

	g.observe("conn1", [32]byte{1})
	g.observe("conn2", [32]byte{2})

	// Not yet idle: both survive.
	now = now.Add(loopEntryIdle - time.Minute)
	g.Prune()
	if len(g.entries) != 2 {
		t.Fatalf("%d entries survived an early prune, want 2", len(g.entries))
	}

	now = now.Add(2 * time.Minute)
	g.Prune()
	if len(g.entries) != 0 {
		t.Errorf("%d entries survived the idle window, want 0", len(g.entries))
	}
}

// A pruned entry loses its count, which is the benign direction.
func TestAPrunedEntryStartsAgain(t *testing.T) {
	g := newLoopGuard()
	now := time.Now()
	g.now = func() time.Time { return now }

	fp := [32]byte{5}
	for range loopThreshold - 1 {
		g.observe("conn1", fp)
	}
	now = now.Add(loopEntryIdle + time.Minute)
	g.Prune()
	if _, tripped := g.observe("conn1", fp); tripped {
		t.Error("a pruned entry kept its count")
	}
}

// A revoked connection's count does not carry into a later identity.
func TestForgetDropsAConnection(t *testing.T) {
	g := newLoopGuard()
	fp := [32]byte{7}
	for range loopThreshold - 1 {
		g.observe("conn1", fp)
	}
	g.forget("conn1")
	if _, tripped := g.observe("conn1", fp); tripped {
		t.Error("the count survived forget")
	}
}

// --------------------------------------------------------------- concurrency

// The guard is hit by every tools/call on every connection at once, so it must
// be safe under -race with real contention.
func TestTheGuardIsSafeUnderConcurrency(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)

	var wg sync.WaitGroup
	for c := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			session := h.as(t, fmt.Sprintf("raceconn%d", n))
			for i := range 10 {
				call(t, session, "read_file", map[string]any{
					"project": "proj", "path": "README.md", "start_line": i + 1, "end_line": i + 1,
				})
			}
		}(c)
	}
	wg.Wait()
}

// ------------------------------------------------------------------- audit

// A refused loop is audited, so the owner can see why the model stopped.
func TestARefusedLoopIsAudited(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)

	args := map[string]any{"project": "proj", "path": "README.md"}
	for range loopThreshold {
		call(t, h.client, "read_file", args)
	}

	entries, err := h.store.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Outcome == "loop_detected" {
			found = true
			if e.Tool != "read_file" {
				t.Errorf("the audit names %q, want read_file", e.Tool)
			}
			if !strings.Contains(e.ArgsSummary, "repeats=") {
				t.Errorf("the audit does not say how many times: %q", e.ArgsSummary)
			}
		}
	}
	if !found {
		t.Error("the refused loop was not audited")
	}
}

// A refused loop reaches the panel, so the owner sees why the model stopped
// rather than a silent stall.
func TestARefusedLoopReachesThePanel(t *testing.T) {
	h, pub := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermRead, store.DecisionAllow)

	args := map[string]any{"project": "proj", "path": "README.md"}
	for range loopThreshold {
		call(t, h.client, "read_file", args)
	}
	if pub.count("loop_detected") != 1 {
		t.Errorf("the panel was told %d times, want 1", pub.count("loop_detected"))
	}
}

// The audit line carries a count, never the arguments: a write_file argument
// is a whole file and has no business in the log.
func TestTheLoopAuditDoesNotCarryArguments(t *testing.T) {
	h, _ := newWriteHarness(t)
	grantPerm(t, h, "conn1", store.PermWrite, store.DecisionAllow)

	secret := "LOOP-AUDIT-SECRET"
	args := map[string]any{
		"project": "proj", "path": "x.txt", "content": secret + "\n", "overwrite": true,
	}
	for range loopThreshold {
		call(t, h.client, "write_file", args)
	}

	entries, err := h.store.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatal(err)
	}
	sawLoop := false
	for _, e := range entries {
		if e.Outcome == "loop_detected" {
			sawLoop = true
		}
		if strings.Contains(e.ArgsSummary, secret) {
			t.Errorf("an audit summary carried the arguments: %q", e.ArgsSummary)
		}
	}
	if !sawLoop {
		t.Fatal("the loop was not audited, so the check above proves nothing")
	}
}

// The refusal is an error result, like every other answer that says nothing
// was done. A success-shaped refusal would let the model believe the work
// happened.
func TestTheRefusalIsAnErrorResult(t *testing.T) {
	res, ok := loopRefusal("read_file", 3).(*mcp.CallToolResult)
	if !ok {
		t.Fatalf("loopRefusal returned %T", loopRefusal("read_file", 3))
	}
	if !res.IsError {
		t.Error("the refusal is not marked as an error")
	}
}

// The same call again, later, is not a loop: an owner who asks for the same
// thing three times over an afternoon is working, not looping. Counting a
// connection's whole history would refuse the third request with a message
// that explains nothing.
func TestTheSameCallLaterIsNotALoop(t *testing.T) {
	g := newLoopGuard()
	now := time.Now()
	g.now = func() time.Time { return now }

	fp := [32]byte{9}
	for range 10 {
		if _, tripped := g.observe("conn1", fp); tripped {
			t.Fatal("a call repeated slowly was refused as a loop")
		}
		now = now.Add(loopWindow + time.Second)
	}
}

// Repeats inside the window still count, which is what makes the guard work.
//
// The window is anchored on the **previous** call, not on the first one, and
// the two are only distinguishable when the gaps add up to more than the window
// while each one stays under it. With one-second gaps the third call is inside
// the window however it is measured, so the correctness review's mutant that
// stopped refreshing the timestamp passed every other test.
func TestRepeatsInsideTheWindowStillCount(t *testing.T) {
	g := newLoopGuard()
	now := time.Now()
	g.now = func() time.Time { return now }

	fp := [32]byte{9}

	// Quick repeats: the third is refused.
	for i := range loopThreshold - 1 {
		now = now.Add(time.Second)
		if _, tripped := g.observe("conn1", fp); tripped {
			t.Fatalf("call %d was refused too early", i+1)
		}
	}
	now = now.Add(time.Second)
	if _, tripped := g.observe("conn1", fp); !tripped {
		t.Error("the third quick repeat was not refused")
	}

	// Gaps under the window that add up to more than it. Each call is within
	// the window of the one before, so the count must keep climbing even though
	// the span from the first call exceeds the window.
	g2 := newLoopGuard()
	t2 := time.Now()
	g2.now = func() time.Time { return t2 }
	for i := range loopThreshold - 1 {
		t2 = t2.Add(loopWindow / 2)
		if _, tripped := g2.observe("conn1", fp); tripped {
			t.Fatalf("call %d was refused too early", i+1)
		}
	}
	t2 = t2.Add(loopWindow / 2)
	if _, tripped := g2.observe("conn1", fp); !tripped {
		t.Error("the third repeat was not refused: the window is anchored on the " +
			"first call rather than on the previous one")
	}

	// A gap past the window is not a loop, whichever call it follows.
	g3 := newLoopGuard()
	t3 := time.Now()
	g3.now = func() time.Time { return t3 }
	g3.observe("conn1", fp)
	t3 = t3.Add(loopWindow + time.Second)
	g3.observe("conn1", fp)
	t3 = t3.Add(loopWindow + time.Second)
	if _, tripped := g3.observe("conn1", fp); tripped {
		t.Error("calls further apart than the window were refused as a loop")
	}
}

// The walk that looks for stored arguments must reach a fixed-size array as
// well as a slice.
//
// The guard already has one array field — the [32]byte fingerprint — so an
// implementation that kept the arguments in a fixed array would be exactly the
// shape a slice-only check walks past. The correctness review built that
// mutant and it survived.
func TestTheWalkReachesAnArrayField(t *testing.T) {
	type withArray struct {
		fp  [32]byte
		raw [512]byte
	}
	secret := "ARRAY-SECRET-MARKER"
	var v withArray
	copy(v.raw[:], secret)

	found := false
	var walk func(rv reflect.Value, path string)
	walk = func(rv reflect.Value, path string) {
		switch rv.Kind() {
		case reflect.String:
			if strings.Contains(rv.String(), secret) {
				found = true
			}
		case reflect.Slice, reflect.Array:
			if rv.Type().Elem().Kind() == reflect.Uint8 {
				if rv.CanAddr() {
					if strings.Contains(string(rv.Bytes()), secret) {
						found = true
					}
					return
				}
				var b strings.Builder
				for i := range rv.Len() {
					b.WriteByte(byte(rv.Index(i).Uint()))
				}
				if strings.Contains(b.String(), secret) {
					found = true
				}
				return
			}
			for i := range rv.Len() {
				walk(rv.Index(i), fmt.Sprintf("%s[%d]", path, i))
			}
		case reflect.Struct:
			for i := range rv.NumField() {
				walk(rv.Field(i), path+"."+rv.Type().Field(i).Name)
			}
		case reflect.Pointer, reflect.Interface:
			if !rv.IsNil() {
				walk(rv.Elem(), path)
			}
		}
	}
	walk(reflect.ValueOf(&v), "entry")
	if !found {
		t.Error("a secret held in an array field was not found: the walk cannot see arrays")
	}
}
