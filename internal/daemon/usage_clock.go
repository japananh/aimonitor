package daemon

import "time"

// schedClock is the time source of UsageScheduler.Run, so tests can step
// through its schedule without waiting.
type schedClock interface {
	Now() time.Time
	NewTimer(d time.Duration) schedTimer
}

// schedTimer is the part of *time.Timer that Run uses.
type schedTimer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(d time.Duration) bool
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) schedTimer { return realTimer{time.NewTimer(d)} }

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time        { return r.t.C }
func (r realTimer) Stop() bool                 { return r.t.Stop() }
func (r realTimer) Reset(d time.Duration) bool { return r.t.Reset(d) }
