package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/arisvia/cyrene-bridge/internal/store"
	"github.com/arisvia/cyrene-bridge/internal/util"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// LoopGuard stops a model that repeats the same call over and over.
//
// The model has no way to notice it is doing this: each call looks like a fresh
// attempt, and a failed call invites a retry. The result is burned quota at
// best, and at worst a stack of identical approval cards or identical
// background processes that nobody asked for.
//
// It runs as receiving middleware on tools/call rather than inside the
// handlers, for two reasons. A guard inside each handler can be forgotten by
// the next one, and a guard after the handler has already done the work. This
// one sits in front of every tool, including ones added later, and it decides
// before anything runs.
//
// Three properties matter, and the tests pin each of them:
//
//   - Nothing executes when the guard trips. The handler is not called at all,
//     so a loop cannot produce a fourth identical build or a fourth card.
//   - Polling is not a loop. approval_status and command_status are called
//     repeatedly with the same arguments by design — the model is waiting for
//     a decision or for a job to finish — so they are exempt. Their polling is
//     bounded by the object being polled: an approval lapses after
//     ApprovalTTL and a job after maxJobLifetime.
//   - The guard is per connection. One connection's repetition must not count
//     against another's, and one connection must not be able to trip another.

// loopWindow bounds how close together repeats have to be to count as a loop.
//
// Without it the guard counts a connection's whole history: an owner who asks
// for the same thing three times over an afternoon would be refused the third
// time, and the refusal would be inexplicable because nothing was looping. A
// loop is repetition with nothing in between, so only repeats that arrive
// within this window of the previous identical call are counted.
//
// It is a trade: a model that retries once every three minutes is not stopped
// by this guard. That is the benign direction — the quota burn is slow, the
// cards are spread out, and a guard that also caught slow legitimate repeats
// would refuse work the owner asked for.
const loopWindow = 2 * time.Minute

// loopAuditInterval is how often a loop refusal for one connection and tool may
// be recorded. The refusal itself happens on every repeat; only the audit row
// is coalesced, so a client that keeps repeating cannot grow the log at its own
// request rate.
const loopAuditInterval = time.Minute

// loopThreshold is how many identical consecutive calls are allowed. The third
// is refused, so a legitimate double check still runs and a tight retry loop
// does not get to create a third card or a third process.
const loopThreshold = 3

// maxLoopEntries bounds the per-connection state. A connection that is gone
// leaves its entry behind until pruned; the cap is what stops a long-lived
// bridge from accumulating them. Eviction can only ever let a loop run
// uncounted, never let something unsafe happen, so the failure mode of being
// too small is a missed loop rather than a broken guard.
const maxLoopEntries = 64

// loopEntryIdle is how long an untouched entry survives. A connection that has
// not called anything for this long is not looping.
const loopEntryIdle = time.Hour

// pollTools are the tools a model legitimately calls repeatedly with the same
// arguments, because the answer is expected to change.
//
// approval_status is how a pending request is collected: the model is told to
// call it with the request_id until the owner decides. command_status is how a
// background job is watched. Blocking either would strand exactly the work
// the guard is meant to protect.
var pollTools = map[string]bool{
	"approval_status": true,
	"command_status":  true,
}

// loopEntry is one connection's last call.
type loopEntry struct {
	fingerprint [32]byte
	repeats     int
	lastSeen    time.Time
}

// loopGuard tracks the last call each connection made.
//
// The arguments are never stored, only their digest: a write_file argument is
// a whole file and a run_command one can carry a long script, so keeping them
// would turn a guard against waste into a memory leak that also holds file
// contents.
type loopGuard struct {
	mu      sync.Mutex
	entries map[string]*loopEntry
	// lastAudit is when a loop refusal was last recorded, per connection and
	// tool, so a client cannot write audit rows at its own request rate.
	lastAudit map[string]time.Time
	// now is replaceable so the idle pruning can be tested without sleeping.
	now func() time.Time
}

func newLoopGuard() *loopGuard {
	return &loopGuard{entries: make(map[string]*loopEntry), now: time.Now}
}

// fingerprint identifies a call: the tool name and its arguments, canonicalised
// so two spellings of the same call match.
//
// The arguments are decoded and re-encoded rather than hashed as they arrived,
// because the same call can arrive with its keys in a different order or with
// different whitespace, and a guard that only recognised byte-identical
// arguments would miss a loop that reformatted between attempts.
//
// A decode failure falls back to the raw bytes: arguments that are not JSON
// cannot be canonicalised, and the same bytes must still match themselves.
func loopFingerprint(tool string, raw json.RawMessage) [32]byte {
	h := sha256.New()
	// A separator that cannot appear in a tool name keeps "ab"+"c" from
	// colliding with "a"+"bc".
	h.Write([]byte(tool))
	h.Write([]byte{0})
	if len(raw) > 0 {
		var v any
		if err := json.Unmarshal(raw, &v); err == nil {
			// json.Marshal sorts map keys, which is what makes the digest
			// independent of the order the client sent them in.
			if canonical, err := json.Marshal(v); err == nil {
				h.Write(canonical)
			} else {
				h.Write(raw)
			}
		} else {
			h.Write(raw)
		}
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// observe records a call and reports whether it should be refused.
//
// It returns the repeat count so the refusal can say how many times the call
// was made; a refusal that only says "stop" leaves the model guessing what it
// did.
func (g *loopGuard) observe(connID string, fp [32]byte) (repeats int, tripped bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	if len(g.entries) >= maxLoopEntries {
		g.pruneLocked(now)
		// Still full after pruning: the oldest entry goes. Being evicted only
		// resets a connection's count, which is the benign direction.
		if len(g.entries) >= maxLoopEntries {
			var oldest string
			var oldestAt time.Time
			for id, e := range g.entries {
				if oldest == "" || e.lastSeen.Before(oldestAt) {
					oldest, oldestAt = id, e.lastSeen
				}
			}
			if oldest != "" {
				delete(g.entries, oldest)
			}
		}
	}

	e, ok := g.entries[connID]
	// A different call, or the same call long enough after the last one that
	// nobody could call it a loop, starts the count again.
	if !ok || e.fingerprint != fp || now.Sub(e.lastSeen) > loopWindow {
		g.entries[connID] = &loopEntry{fingerprint: fp, repeats: 1, lastSeen: now}
		return 1, false
	}
	e.repeats++
	e.lastSeen = now
	return e.repeats, e.repeats >= loopThreshold
}

// ForgetConnection drops a connection's loop state. The panel calls it when it
// revokes a connection, so an entry never outlives the identity it belongs to.
//
// The count could not be inherited in practice — a connection id is derived
// from a random refresh token, so a later pairing gets a new one — but the
// guard is the only place holding per-connection state that revocation does not
// already clear, and leaving it behind would be holding it for nobody.
func (s *Server) ForgetConnection(connID string) {
	if s == nil || s.loops == nil {
		return
	}
	s.loops.forget(connID)
}

// auditAllowed reports whether a loop refusal for this connection and tool may
// be recorded now. One row per window is enough to show that a loop happened;
// the count in the row says how far it went.
func (g *loopGuard) auditAllowed(connID, tool string) bool {
	key := connID + "\x00" + tool
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if g.lastAudit == nil {
		g.lastAudit = map[string]time.Time{}
	}
	// The table is bounded by the same ceiling as the entries, so a client
	// cannot grow it by varying the tool name.
	if len(g.lastAudit) >= maxLoopEntries {
		for k, at := range g.lastAudit {
			if now.Sub(at) > loopAuditInterval {
				delete(g.lastAudit, k)
			}
		}
		if len(g.lastAudit) >= maxLoopEntries {
			return false
		}
	}
	if at, ok := g.lastAudit[key]; ok && now.Sub(at) < loopAuditInterval {
		return false
	}
	g.lastAudit[key] = now
	return true
}

// forget drops a connection's state.
func (g *loopGuard) forget(connID string) {
	g.mu.Lock()
	delete(g.entries, connID)
	prefix := connID + "\x00"
	for k := range g.lastAudit {
		if strings.HasPrefix(k, prefix) {
			delete(g.lastAudit, k)
		}
	}
	g.mu.Unlock()
}

// Prune drops entries that have not been used recently. It is exported for the
// tests: pruning inside observe only happens when the table is full, so a test
// that has to fill the table to reach it is testing the table size rather than
// the pruning.
func (g *loopGuard) Prune() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(g.now())
}

// pruneLocked removes entries that have not been used recently.
func (g *loopGuard) pruneLocked(now time.Time) {
	for id, e := range g.entries {
		if now.Sub(e.lastSeen) > loopEntryIdle {
			delete(g.entries, id)
		}
	}
}

// middleware wraps the tool call handler.
//
// Anything that is not tools/call passes straight through: the guard has no
// opinion about initialize or tools/list, and refusing them would break the
// handshake rather than stop a loop.
func (g *loopGuard) middleware(s *Server) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/call" || !mcp.HasParams(req) {
				return next(ctx, method, req)
			}
			params, ok := req.GetParams().(*mcp.CallToolParamsRaw)
			if !ok {
				// Not a type this build knows. Letting it through silently
				// would turn a guard into a comment the moment the SDK changes
				// the params type, and nothing would say so.
				slog.Warn("the loop guard could not read the tool call's parameters; "+
					"the call was not counted", "method", method)
				return next(ctx, method, req)
			}
			if pollTools[params.Name] {
				return next(ctx, method, req)
			}
			extra := req.GetExtra()
			if extra == nil || extra.TokenInfo == nil || extra.TokenInfo.UserID == "" {
				// No identity means nothing to scope the count to. A call the
				// tool layer will refuse anyway is not a loop to stop here.
				return next(ctx, method, req)
			}
			connID := extra.TokenInfo.UserID
			fp := loopFingerprint(params.Name, params.Arguments)
			repeats, tripped := g.observe(connID, fp)
			if !tripped {
				return next(ctx, method, req)
			}

			// Refused before the handler runs, so nothing was executed and no
			// approval card was created.
			// The tool name is whatever the client sent, and the request body is
			// capped at 1 MiB, so it is bounded here the same way every other
			// audit summary is. A name that is not a tool this build registers
			// is not a tool at all, and recording it verbatim would put a
			// megabyte of client text in the log.
			name := util.TruncateUTF8(params.Name, maxAuditSummary)
			// One row per refusal would let a client that keeps repeating a call
			// write audit rows at its own request rate. The refusal still
			// happens every time; only the record is coalesced.
			if g.auditAllowed(connID, name) {
				_ = s.store.Audit(ctx, store.AuditEntry{
					ConnectionID: connID,
					Tool:         name,
					ArgsSummary:  fmt.Sprintf("repeats=%d", repeats),
					Outcome:      "loop_detected",
				})
			}
			if s.events != nil {
				s.events.Publish("loop_detected", map[string]any{
					"connection_id": connID,
					"tool":          name,
					"repeats":       repeats,
				})
			}
			return loopRefusal(name, repeats), nil
		}
	}
}

// loopRefusal is what the model gets instead of running the call.
//
// It is an error result, like every other answer that says nothing was done:
// a result that reads as success would be the worse failure, because the model
// would carry on believing the work happened. The message names the three ways
// out, because a bare "stop" leaves a model that does not know what else to do
// with the task it was in the middle of.
func loopRefusal(tool string, repeats int) mcp.Result {
	return jsonResult(map[string]any{
		"status":  "loop_detected",
		"tool":    tool,
		"repeats": repeats,
		"message": fmt.Sprintf("This is the same call to %s with the same arguments, made %d times in a row, "+
			"so it was not carried out.", tool, repeats),
		"next_step": "Do not make this call again. " +
			"If the call said status \"pending\", call approval_status with its request_id to collect the answer instead of repeating it. " +
			"If it failed, read the message it returned and change what you pass. " +
			"If the answer has not changed, say what you found and wait for the user rather than asking again.",
	}, true)
}
