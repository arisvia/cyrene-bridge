// Package notify shows a desktop notification when a tool call needs the
// owner's decision.
//
// The panel's SSE channel only reaches a tab that is open. An approval that
// waits behind a backgrounded browser is an approval nobody sees, and the
// request lapses after ApprovalTTL while the model waits for an answer that
// will never come. A desktop notification is what closes that gap.
//
// Two properties matter, and both are about what the notification reveals:
//
//   - It carries no detail from the request. A desktop notification is shown
//     on a lock screen, in a screen share and to anyone standing nearby, so it
//     says that something needs a decision and where to make it — not the
//     command, not the paths, not the diff. The detail is in the panel, behind
//     the password.
//   - It is rate limited and coalesced. A model in a loop would otherwise
//     produce a notification per call, which is both useless and a way to
//     bury the one that mattered.
package notify

import (
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gen2brain/beeep"
)

// Limits on what one notification may say and how often it may appear.
const (
	// maxTitleBytes and maxBodyBytes bound the two strings. They are short
	// because a notification is a prompt to look at the panel, not a report:
	// anything long enough to need a scroll is in the wrong place.
	maxTitleBytes = 64
	maxBodyBytes  = 160

	// minInterval is the quiet period after a notification. Requests that
	// arrive inside it are counted rather than shown, and the count is
	// included in the next one, so a burst produces one notification that says
	// how many are waiting rather than one per request.
	minInterval = 20 * time.Second

	// maxCount is the ceiling on the suppressed counter. Past it the number
	// stops being informative, and an unbounded counter is an unbounded
	// number in a string.
	maxCount = 99

	// showTimeout bounds one call into the desktop session. Measured at about
	// 125 ms on Windows; the bound is what stops a host whose notification
	// service is wedged from holding a tool call open.
	showTimeout = 5 * time.Second
)

// appName is what the operating system shows as the notification's source.
const appName = "Cyrene Bridge"

// Notifier shows desktop notifications, rate limited.
//
// A nil *Notifier is usable and does nothing, so a caller that runs without
// notifications — the tests, a headless host — needs no special case.
//
// Showing is synchronous. It is called from the approval path, which is
// already inside the same-turn wait window, and the measured cost is a
// fraction of a second; a goroutine would buy nothing and would make the
// ordering of notifications against the requests that caused them undefined.
type Notifier struct {
	mu       sync.Mutex
	last     time.Time
	pending  int
	now      func() time.Time
	show     func(title, body string) error
	disabled bool
}

// New returns a Notifier. When enabled is false every call is a no-op, which
// is how -no-notify is honoured without the callers checking.
func New(enabled bool) *Notifier {
	return &Notifier{
		now:      time.Now,
		show:     showDesktop,
		disabled: !enabled,
	}
}

// setAppNameOnce names the application for the desktop session.
//
// beeep.AppName is a package-level variable, and showDesktop runs on a
// goroutine of its own with a five-second bound, so a wedged notification
// service can leave two calls overlapping — two concurrent writes to one
// variable. Writing it once at startup removes the write from the path
// entirely.
var setAppNameOnce = sync.OnceFunc(func() { beeep.AppName = appName })

// showDesktop is the real notification path, isolated so a test can replace it
// without touching the operating system.
func showDesktop(title, body string) error {
	setAppNameOnce()
	return beeep.Notify(title, body, "")
}

// ApprovalPending tells the owner that a tool call is waiting for a decision.
//
// The text is built here rather than by the caller, so every notification
// carries the same shape and no caller can widen what appears on a lock screen.
func (n *Notifier) ApprovalPending() {
	n.send("Approval needed", waitingBody())
}

// waitingBody is the body for a pending approval. It names the panel and the
// number waiting, and nothing about what the request would do.
func waitingBody() string {
	return "A tool call is waiting for your decision. Open the Cyrene Bridge panel."
}

// send shows a notification unless one was shown recently.
//
// A failure to show is logged and dropped: a desktop notification is a
// convenience, and a host without a notification service must not turn an
// approval into an error.
func (n *Notifier) send(title, body string) {
	if n == nil || n.disabled {
		return
	}
	title = bound(title, maxTitleBytes)
	body = bound(body, maxBodyBytes)

	n.mu.Lock()
	now := n.now()
	// Requests inside the quiet period are counted, not shown. The counter is
	// clamped where it is kept rather than where it is printed, so no path can
	// read an unbounded number out of it.
	if !n.last.IsZero() && now.Sub(n.last) < minInterval {
		if n.pending < maxCount {
			n.pending++
		}
		n.mu.Unlock()
		return
	}
	suppressed := n.pending
	n.pending = 0
	n.last = now
	show := n.show
	n.mu.Unlock()

	if suppressed > 0 {
		suffix := " more arrived while the last one was showing."
		if suppressed >= maxCount {
			suffix = "+ more arrived while the last one was showing."
		}
		body = bound(body+" "+itoa(suppressed)+suffix, maxBodyBytes)
	}
	if err := showWithTimeout(show, title, body); err != nil {
		slog.Debug("a desktop notification could not be shown", "err", err)
	}
}

// showWithTimeout calls show and gives up waiting after showTimeout.
//
// The timeout does not cancel show — the desktop library offers nothing to
// cancel with — it only stops the caller waiting. A wedged notification
// service leaks one goroutine rather than holding a tool call open.
func showWithTimeout(show func(title, body string) error, title, body string) error {
	done := make(chan error, 1)
	go func() { done <- show(title, body) }()
	timer := time.NewTimer(showTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errTimeout
	}
}

// errTimeout reports that the desktop session did not answer in time.
var errTimeout = timeoutError{}

type timeoutError struct{}

func (timeoutError) Error() string { return "the notification service did not answer in time" }

// bound shortens s to at most n bytes, ellipsis included, without splitting a
// UTF-8 sequence.
//
// The ellipsis is counted inside n. The earlier version appended it after
// cutting to n, so a caller that checked the result against n saw n+3 bytes.
func bound(s string, n int) string {
	s = strings.TrimSpace(s)
	const ellipsis = "…"
	if len(s) <= n {
		return s
	}
	// Room for the ellipsis, measured in bytes rather than runes because the
	// ceiling is a byte count.
	limit := n - len(ellipsis)
	if limit <= 0 {
		return ""
	}
	cut := limit
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + ellipsis
}

// itoa avoids importing strconv for three digits.
func itoa(n int) string {
	if n <= 0 {
		return "0"
	}
	var buf [4]byte
	i := len(buf)
	for n > 0 && i > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
