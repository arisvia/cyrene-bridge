package notify

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder captures what would have been shown, standing in for the desktop.
type recorder struct {
	mu     sync.Mutex
	calls  []string
	err    error
	delay  time.Duration
	notify chan struct{}
}

func newRecorder() *recorder {
	return &recorder{notify: make(chan struct{}, 32)}
}

func (r *recorder) show(title, body string) error {
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	r.mu.Lock()
	r.calls = append(r.calls, title+"\n"+body)
	err := r.err
	r.mu.Unlock()
	select {
	case r.notify <- struct{}{}:
	default:
	}
	return err
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *recorder) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) == 0 {
		return ""
	}
	return r.calls[len(r.calls)-1]
}

func (r *recorder) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.calls, "\n---\n")
}

// newTestNotifier returns a Notifier whose clock and desktop are both under
// the test's control.
func newTestNotifier(t *testing.T) (*Notifier, *recorder, *time.Time) {
	t.Helper()
	rec := newRecorder()
	now := time.Now()
	n := New(true)
	n.show = rec.show
	n.now = func() time.Time { return now }
	return n, rec, &now
}

// --------------------------------------------------------------- content

// A notification is shown on a lock screen and in a screen share, so it must
// say that a decision is needed and where to make it — and nothing about what
// the request would do.
func TestTheNotificationCarriesNoDetail(t *testing.T) {
	n, rec, _ := newTestNotifier(t)
	n.ApprovalPending()

	text := rec.all()
	for _, want := range []string{"Approval needed", "panel"} {
		if !strings.Contains(text, want) {
			t.Errorf("the notification does not say %q: %q", want, text)
		}
	}
	// The shape is fixed by the package, so nothing a caller could pass can
	// appear here. What the check really proves is that the text is short and
	// built from constants: a body long enough to carry a command would have
	// to come from somewhere.
	if len(text) > maxTitleBytes+maxBodyBytes+2 {
		t.Errorf("the notification is %d bytes, too long to be a fixed prompt: %q", len(text), text)
	}
}

// The body never names a path, a command or a file, whatever the caller does.
// ApprovalPending takes no arguments, so there is nothing to pass; the test
// states that so a later signature change that adds one fails here.
func TestApprovalPendingTakesNoRequestDetail(t *testing.T) {
	// A compile-time statement of the property: the function has no
	// parameters, so a request's command or paths cannot reach the text.
	var f func() = (&Notifier{}).ApprovalPending
	if f == nil {
		t.Fatal("unreachable")
	}
}

// ---------------------------------------------------------------- rate limit

// A second request inside the quiet period is counted, not shown: a model in a
// loop must not produce a notification per call.
func TestABurstProducesOneNotification(t *testing.T) {
	n, rec, _ := newTestNotifier(t)
	for range 10 {
		n.ApprovalPending()
	}
	if rec.count() != 1 {
		t.Errorf("%d notifications were shown for a burst of 10, want 1", rec.count())
	}
}

// The suppressed count reaches the next notification, so the owner learns that
// more arrived rather than seeing a single request forever.
func TestTheSuppressedCountIsReported(t *testing.T) {
	n, rec, now := newTestNotifier(t)

	n.ApprovalPending() // shown
	for range 4 {
		n.ApprovalPending() // suppressed
	}
	if rec.count() != 1 {
		t.Fatalf("%d were shown before the quiet period ended, want 1", rec.count())
	}

	*now = now.Add(minInterval + time.Second)
	n.ApprovalPending()

	if rec.count() != 2 {
		t.Fatalf("%d were shown after the quiet period, want 2", rec.count())
	}
	if !strings.Contains(rec.last(), "4 more") {
		t.Errorf("the second notification does not report the 4 suppressed requests: %q", rec.last())
	}
}

// Once the quiet period has passed with nothing suppressed, the notification
// goes back to the plain text: a stale count would be a lie.
func TestTheCountIsNotCarriedForwardForever(t *testing.T) {
	n, rec, now := newTestNotifier(t)

	n.ApprovalPending()
	n.ApprovalPending() // suppressed
	*now = now.Add(minInterval + time.Second)
	n.ApprovalPending()

	*now = now.Add(2 * minInterval)
	n.ApprovalPending()
	if strings.Contains(rec.last(), "more arrived") {
		t.Errorf("a stale count was reported: %q", rec.last())
	}
}

// The quiet period is measured from the last notification shown, not from the
// first request.
func TestTheQuietPeriodIsMeasuredFromTheLastShown(t *testing.T) {
	n, rec, now := newTestNotifier(t)

	n.ApprovalPending()
	// A long gap, then a request just before the window closes.
	*now = now.Add(minInterval - time.Second)
	n.ApprovalPending()
	if rec.count() != 1 {
		t.Errorf("%d were shown, want 1: the window is measured from the last shown", rec.count())
	}

	*now = now.Add(2 * time.Second)
	n.ApprovalPending()
	if rec.count() != 2 {
		t.Errorf("%d were shown, want 2", rec.count())
	}
}

// The counter is bounded, so a long burst cannot produce an unbounded number
// in the notification's text.
func TestTheSuppressedCountIsBounded(t *testing.T) {
	n, rec, now := newTestNotifier(t)

	n.ApprovalPending()
	for range maxCount * 3 {
		n.ApprovalPending()
	}
	*now = now.Add(minInterval + time.Second)
	n.ApprovalPending()

	body := rec.last()
	if !strings.Contains(body, itoa(maxCount)) {
		t.Errorf("the count was not clamped to %d: %q", maxCount, body)
	}
	if len(body) > maxBodyBytes {
		t.Errorf("the body is %d bytes, past the %d ceiling", len(body), maxBodyBytes)
	}
}

// ------------------------------------------------------------------- states

// A disabled notifier does nothing, which is how -no-notify is honoured.
func TestADisabledNotifierShowsNothing(t *testing.T) {
	rec := newRecorder()
	n := New(false)
	n.show = rec.show
	n.ApprovalPending()
	if rec.count() != 0 {
		t.Error("a disabled notifier showed something")
	}
}

// A nil notifier is usable, so a caller that runs without notifications needs
// no special case.
func TestANilNotifierIsSafe(t *testing.T) {
	var n *Notifier
	n.ApprovalPending() // must not panic
}

// A host without a notification service must not turn an approval into an
// error: the failure is dropped.
func TestAFailureToShowIsDropped(t *testing.T) {
	n, rec, _ := newTestNotifier(t)
	rec.err = errors.New("no notification service")

	// The recover is what makes the assertion: a notifier that turned a
	// missing notification service into a panic would take the approval path
	// down with it, and the call alone would not notice.
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a failed notification panicked: %v", r)
		}
	}()

	n.ApprovalPending()
	if rec.count() != 1 {
		t.Error("the notifier did not try to show anything")
	}
	// The quiet period still started, so a broken service does not cause a
	// retry storm either.
	n.ApprovalPending()
	if rec.count() != 1 {
		t.Errorf("%d attempts were made, want 1: a failing service must not be retried per request", rec.count())
	}
}

// A wedged notification service is given up on rather than holding the tool
// call open.
func TestAWedgedServiceDoesNotBlockTheCaller(t *testing.T) {
	rec := newRecorder()
	rec.delay = showTimeout + 2*time.Second
	n := New(true)
	n.show = rec.show

	done := make(chan struct{})
	go func() {
		n.ApprovalPending()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(showTimeout + time.Second):
		t.Fatal("the notifier blocked past its own timeout")
	}
}

// ------------------------------------------------------------------ helpers

func TestBoundDoesNotSplitACharacter(t *testing.T) {
	// A three-byte character straddling the limit must not be cut in half.
	s := strings.Repeat("a", maxBodyBytes-1) + "中" + strings.Repeat("b", 20)
	got := bound(s, maxBodyBytes)
	if len(got) > maxBodyBytes+len("…") {
		t.Errorf("bound returned %d bytes for a limit of %d", len(got), maxBodyBytes)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("a truncated string was not marked: %q", got)
	}
	for _, r := range got {
		if r == 0xFFFD {
			t.Errorf("bound produced an invalid character: %q", got)
		}
	}
}

func TestBoundLeavesAShortStringAlone(t *testing.T) {
	if got := bound("  short  ", maxBodyBytes); got != "short" {
		t.Errorf("bound(%q) = %q", "  short  ", got)
	}
}

func TestItoa(t *testing.T) {
	for in, want := range map[int]string{0: "0", -1: "0", 1: "1", 9: "9", 10: "10", 99: "99", 123: "123"} {
		if got := itoa(in); got != want {
			t.Errorf("itoa(%d) = %q, want %q", in, got, want)
		}
	}
}

// The notifier is called from the approval path, which several connections can
// reach at once.
func TestTheNotifierIsSafeUnderConcurrency(t *testing.T) {
	rec := newRecorder()
	n := New(true)
	n.show = rec.show

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n.ApprovalPending()
		}()
	}
	wg.Wait()
	if rec.count() != 1 {
		t.Errorf("%d notifications were shown for a concurrent burst, want 1", rec.count())
	}
}
