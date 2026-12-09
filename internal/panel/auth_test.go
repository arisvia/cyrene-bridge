package panel

import (
	"testing"
	"time"
)

func TestLockoutForGrowsAndCaps(t *testing.T) {
	prev := time.Duration(0)
	for n := 1; n <= 30; n++ {
		d := lockoutFor(n)
		if d <= 0 {
			t.Fatalf("lockoutFor(%d) = %v, want a positive wait", n, d)
		}
		if d > lockoutMax {
			t.Errorf("lockoutFor(%d) = %v, exceeds the cap %v", n, d, lockoutMax)
		}
		if n > 1 && n <= 12 && d < prev {
			t.Errorf("lockoutFor(%d) = %v is shorter than lockoutFor(%d) = %v", n, d, n-1, prev)
		}
		prev = d
	}
	if lockoutFor(0) != lockoutBase {
		t.Errorf("lockoutFor(0) = %v, want the base wait %v", lockoutFor(0), lockoutBase)
	}
}

// The failure count must not reset when a window lapses: otherwise an attacker
// gets a few guesses per window forever, which is no protection for a weak
// -password.
func TestLoginFailuresAreCumulative(t *testing.T) {
	a := &Auth{loginFailures: make(map[string]*loginState)}
	const ip = "203.0.113.7"

	for range 3 {
		a.recordLoginFailure(ip)
	}
	st := a.loginFailures[ip]
	if st == nil || st.failures != 3 {
		t.Fatalf("failures = %v, want 3", st)
	}

	// Simulate a long quiet period: the lock has expired, but the count must
	// survive so the next failure costs more, not less.
	st.lockedUntil = time.Now().Add(-time.Hour)
	st.lastFailure = time.Now().Add(-time.Hour)
	if ok, _ := a.loginAllowed(ip); !ok {
		t.Fatal("an expired lock should allow an attempt")
	}
	a.recordLoginFailure(ip)
	if got := a.loginFailures[ip].failures; got != 4 {
		t.Errorf("failures after the lapse = %d, want 4 (the count must not reset)", got)
	}
	if got, want := lockoutFor(4), lockoutBase*8; got != want {
		t.Errorf("lockout after 4 failures = %v, want %v", got, want)
	}
}

func TestLoginAllowedRespectsLock(t *testing.T) {
	a := &Auth{loginFailures: make(map[string]*loginState)}
	const ip = "198.51.100.9"

	if ok, wait := a.loginAllowed(ip); !ok || wait != 0 {
		t.Fatalf("an unknown address should be allowed, got ok=%v wait=%v", ok, wait)
	}
	a.recordLoginFailure(ip)
	ok, wait := a.loginAllowed(ip)
	if ok {
		t.Error("an address that just failed should be locked")
	}
	if wait <= 0 || wait > lockoutBase {
		t.Errorf("wait = %v, want a short positive wait", wait)
	}
}

func TestSuccessfulLoginClearsFailures(t *testing.T) {
	a := &Auth{loginFailures: make(map[string]*loginState)}
	const ip = "192.0.2.4"
	for range 5 {
		a.recordLoginFailure(ip)
	}
	a.clearLoginFailures(ip)
	if _, ok := a.loginFailures[ip]; ok {
		t.Error("a successful sign-in must clear the failure count")
	}
	if ok, _ := a.loginAllowed(ip); !ok {
		t.Error("an address with no recorded failures should be allowed")
	}
}

func TestSweepLoginsDropsOnlyIdleEntries(t *testing.T) {
	a := &Auth{loginFailures: make(map[string]*loginState)}
	a.loginFailures["idle"] = &loginState{failures: 9, lastFailure: time.Now().Add(-2 * loginStateTTL)}
	a.loginFailures["recent"] = &loginState{failures: 1, lastFailure: time.Now()}
	a.SweepLogins()
	if _, ok := a.loginFailures["idle"]; ok {
		t.Error("an idle entry should have been swept")
	}
	if _, ok := a.loginFailures["recent"]; !ok {
		t.Error("a recent entry must be kept")
	}
}
