package daemon

import (
	"sync"
	"testing"
	"time"
)

// fakeClock is a manual schedClock: time moves only through Advance, and a
// timer fires only when Advance reaches its deadline.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	armed  chan struct{} // one send per NewTimer/Reset, so a test can wait for Run to reschedule
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), armed: make(chan struct{}, 1024)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) schedTimer {
	t := &fakeTimer{c: c, ch: make(chan time.Time, 1)}
	c.mu.Lock()
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	t.Reset(d)
	return t
}

// Advance moves time forward and fires the timers that come due. It returns
// how many fired.
func (c *fakeClock) Advance(d time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	fired := 0
	for _, t := range c.timers {
		if t.active && !t.deadline.After(c.now) {
			t.fire(c.now)
			fired++
		}
	}
	return fired
}

// waitArmed blocks until Run has armed a timer since the last call.
func (c *fakeClock) waitArmed(t *testing.T) {
	t.Helper()
	select {
	case <-c.armed:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduler did not arm a timer")
	}
}

// remaining is the wait left on the single active timer.
func (c *fakeClock) remaining() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.timers {
		if t.active {
			return t.deadline.Sub(c.now)
		}
	}
	return 0
}

type fakeTimer struct {
	c        *fakeClock
	ch       chan time.Time
	deadline time.Time
	active   bool
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

// fire must be called with c.mu held.
func (t *fakeTimer) fire(now time.Time) {
	t.active = false
	select {
	case t.ch <- now:
	default:
	}
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.active = false
	return was
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.active
	t.deadline = t.c.now.Add(d)
	t.active = true
	if d <= 0 {
		t.fire(t.c.now)
	}
	select {
	case t.c.armed <- struct{}{}:
	default:
	}
	return was
}

// The wall-clock adapter passes its durations through. A timer never fires
// early, so the lower bound cannot flake.
func TestRealClock_TimerWaitsItsDuration(t *testing.T) {
	const d = 50 * time.Millisecond
	wait := func(timer schedTimer, start time.Time, op string) {
		t.Helper()
		select {
		case <-timer.C():
		case <-time.After(5 * time.Second):
			t.Fatalf("%s(%v): timer did not fire", op, d)
		}
		if got := time.Since(start); got < d {
			t.Fatalf("%s(%v): timer fired after %v", op, d, got)
		}
	}

	start := time.Now()
	timer := realClock{}.NewTimer(d)
	defer timer.Stop()
	wait(timer, start, "NewTimer")

	start = time.Now()
	timer.Reset(d)
	wait(timer, start, "Reset")
}
