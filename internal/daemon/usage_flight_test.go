package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/japananh/aimonitor/internal/provider"
	"github.com/japananh/aimonitor/internal/provider/claude"
	"github.com/japananh/aimonitor/internal/secret"
	"github.com/japananh/aimonitor/internal/store"
	"github.com/japananh/aimonitor/internal/util/filelock"
)

const usageOKBody = `{"five_hour":{"utilization":10,"resets_at":"2099-01-01T00:00:00Z"},"seven_day":{"utilization":5,"resets_at":"2099-01-07T00:00:00Z"}}`

// flightEnv is one fake account with a valid stash and a counting fake
// Anthropic usage endpoint.
type flightEnv struct {
	st      *store.Store
	acct    store.Account
	fetcher *claude.UsageFetcher
	calls   *atomic.Int32
	status  *atomic.Int32 // response status; 0 = 200
	retry   string        // Retry-After header on a 429
}

func newFlightEnv(t *testing.T) *flightEnv {
	t.Helper()
	restore := claude.SetKeyringForTest(secret.NewMemoryKeyring())
	t.Cleanup(restore)
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(func() { usageClock = time.Now })

	ctx := context.Background()
	// A file store: the usage lock lives beside the database, and an in-memory
	// store has none.
	st, err := store.Open(filepath.Join(t.TempDir(), "aimonitor.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	acct, err := st.CreateAccount(ctx, store.Account{Label: "fake-label", KeyringRef: "ref-flight"})
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}
	blob := stashBlob("sk-ok", "rt-ok", time.Now().Add(time.Hour))
	if err := claude.StashCredential(ctx, acct.KeyringRef, provider.Credential{Bytes: blob}); err != nil {
		t.Fatalf("seed stash: %v", err)
	}

	env := &flightEnv{st: st, acct: acct, calls: &atomic.Int32{}, status: &atomic.Int32{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		env.calls.Add(1)
		time.Sleep(40 * time.Millisecond) // let concurrent callers overlap
		if code := int(env.status.Load()); code != 0 {
			if env.retry != "" {
				w.Header().Set("Retry-After", env.retry)
			}
			w.WriteHeader(code)
			return
		}
		_, _ = w.Write([]byte(usageOKBody))
	}))
	t.Cleanup(srv.Close)
	env.fetcher = &claude.UsageFetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	return env
}

func (e *flightEnv) refresh(ctx context.Context) (provider.Limits, error) {
	return RefreshAccountUsage(ctx, e.st, e.fetcher, &claude.TokenRefresher{}, e.acct)
}

// Concurrent refreshes (daemon + CLI processes contend on the same flock the
// goroutines do: flock is per open file) make one HTTP call; the rest are
// served the winner's snapshot as a fresh-skip.
func TestUsageFlight_ConcurrentRefreshesCoalesce(t *testing.T) {
	env := newFlightEnv(t)
	const callers = 5
	errs := env.refreshConcurrently(context.Background(), callers)

	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls = %d, want 1", got)
	}
	var ok, fresh int
	for _, err := range errs {
		var skip *RefreshSkippedError
		switch {
		case err == nil:
			ok++
		case errors.As(err, &skip) && skip.Reason == SkipFresh && skip.HasCached:
			fresh++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || fresh != callers-1 {
		t.Errorf("ok=%d fresh-skips=%d, want 1 and %d", ok, fresh, callers-1)
	}
}

// refreshConcurrently runs n refreshes at once and returns their errors.
func (e *flightEnv) refreshConcurrently(ctx context.Context, n int) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.refresh(ctx)
		}()
	}
	wg.Wait()
	return errs
}

// Spamming the manual refresh costs one call. The clicks must overlap: the
// freshness gate alone already stops back-to-back ones, but overlapping
// callers all read the gate before the first one has stored its snapshot.
// Only the lock, with the gate re-checked under it, holds them back.
func TestUsageFlight_SpamRefreshMakesOneCall(t *testing.T) {
	env := newFlightEnv(t)
	var wg sync.WaitGroup
	for range 4 { // four "windows", three clicks each
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 3 {
				_, _ = env.refresh(context.Background())
			}
		}()
	}
	wg.Wait()
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls = %d, want 1", got)
	}
}

// A 429 with Retry-After blocks every later call until the cooldown expires,
// then the account is fetched again. Callers that overlap the 429 wait behind
// it and see the cooldown it set: one request, one strike.
func TestUsageFlight_RetryAfterBlocksUntilExpiry(t *testing.T) {
	env := newFlightEnv(t)
	env.status.Store(http.StatusTooManyRequests)
	env.retry = "120"
	start := time.Now()
	usageClock = func() time.Time { return start }

	var throttled, cooling int
	for _, err := range env.refreshConcurrently(context.Background(), 5) {
		var skip *RefreshSkippedError
		switch {
		case claude.IsThrottledError(err):
			throttled++
		case errors.As(err, &skip) && skip.Reason == SkipRateLimited:
			cooling++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if throttled != 1 || cooling != 4 {
		t.Fatalf("429s=%d rate-limited skips=%d, want 1 and 4", throttled, cooling)
	}
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls for overlapping callers = %d, want 1", got)
	}
	cur, err := env.st.GetAccountByID(context.Background(), env.acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.ThrottleStrikes != 1 {
		t.Fatalf("throttle strikes = %d, want 1", cur.ThrottleStrikes)
	}

	usageClock = func() time.Time { return start.Add(90 * time.Second) }
	var skip *RefreshSkippedError
	if _, err := env.refresh(context.Background()); !errors.As(err, &skip) || skip.Reason != SkipRateLimited {
		t.Fatalf("refresh inside Retry-After: err = %v, want rate-limited skip", err)
	}
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls inside the cooldown = %d, want 1", got)
	}

	env.status.Store(0)
	usageClock = func() time.Time { return start.Add(3 * time.Minute) }
	if _, err := env.refresh(context.Background()); err != nil {
		t.Fatalf("refresh after expiry: %v", err)
	}
	if got := env.calls.Load(); got != 2 {
		t.Fatalf("HTTP calls after expiry = %d, want 2", got)
	}
}

// A timer tick right after a manual refresh makes no call; once the snapshot
// is older than the timer floor it fetches.
func TestUsageScheduler_TimerTickRespectsFreshSnapshot(t *testing.T) {
	env := newFlightEnv(t)
	ctx := context.Background()
	fp := &fakeProvider{}
	fp.active = provider.Credential{Bytes: append([]byte(nil), goodCred...)}
	u := &UsageScheduler{
		Store:         env.st,
		Provider:      fp,
		Fetcher:       env.fetcher,
		ResolveActive: func(context.Context) (store.Account, bool, error) { return env.acct, true, nil },
	}
	u.defaults()

	if got := u.timerFloor(ctx, env.acct); got != 270*time.Second {
		t.Fatalf("timerFloor = %v, want baseline-jitter = 4m30s", got)
	}

	// The manual refresh, 20 s ago.
	if err := env.st.PutLimits(ctx, env.acct.ID, provider.Limits{Source: "oauth", FetchedAt: time.Now().Add(-20 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	var skip *RefreshSkippedError
	if err := u.tick(ctx, timerFloorAge, TriggerTimer); !errors.As(err, &skip) || skip.Reason != SkipFresh {
		t.Fatalf("tick after a manual refresh: err = %v, want fresh skip", err)
	}
	if got := env.calls.Load(); got != 0 {
		t.Fatalf("HTTP calls = %d, want 0", got)
	}

	if err := env.st.PutLimits(ctx, env.acct.ID, provider.Limits{Source: "oauth", FetchedAt: time.Now().Add(-290 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := u.tick(ctx, timerFloorAge, TriggerTimer); err != nil {
		t.Fatalf("tick on an old snapshot: %v", err)
	}
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls = %d, want 1", got)
	}
}

// One log line per attempt, skipped or not: account id, trigger, outcome; never
// the label.
func TestUsageFlight_LogsEveryAttempt(t *testing.T) {
	var buf bytes.Buffer
	SetLogWriter(&buf)
	t.Cleanup(func() { SetLogWriter(nil) })
	env := newFlightEnv(t)
	ctx := WithUsageTrigger(context.Background(), TriggerCLI)

	_, _ = env.refresh(ctx) // ok
	_, _ = env.refresh(ctx) // skip-fresh

	env.status.Store(http.StatusTooManyRequests)
	env.retry = "120"
	if err := env.st.PutLimits(ctx, env.acct.ID, provider.Limits{Source: "oauth", FetchedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	_, _ = env.refresh(ctx) // 429
	_, _ = env.refresh(ctx) // skip-gate (cooling down)

	out := buf.String()
	for _, want := range []string{
		"trigger=cli outcome=ok",
		"trigger=cli outcome=skip-fresh",
		"trigger=cli outcome=429 retry_after=2m0s",
		"trigger=cli outcome=skip-gate reason=rate-limited",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "usage fetch") {
			continue
		}
		if !strings.Contains(line, "account_id=") || strings.Contains(line, "fake-label") {
			t.Errorf("attempt line must carry account_id and never the label: %s", line)
		}
	}
}

// A held lock makes the second caller wait, then give up with an error and no
// HTTP call; an unusable lock directory must not stop fetching.
func TestUsageFlight_LockHeldAndLockUnavailable(t *testing.T) {
	env := newFlightEnv(t)
	lockPath, ok := usageLockPath(env.st, env.acct.ID)
	if !ok {
		t.Fatal("a file store must have a usage lock path")
	}
	held, err := filelock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	old := usageFlightWait
	usageFlightWait = 150 * time.Millisecond
	t.Cleanup(func() { usageFlightWait = old })

	if _, err := env.refresh(context.Background()); !errors.Is(err, errUsageLockTimeout) {
		t.Fatalf("err = %v, want lock timeout", err)
	}
	if got := env.calls.Load(); got != 0 {
		t.Fatalf("HTTP calls while another fetch holds the lock = %d, want 0", got)
	}
	_ = held.Release()

	// A directory where the lock file should be: opening it fails with
	// something other than "held".
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := env.refresh(context.Background()); err != nil {
		t.Fatalf("refresh with unusable lock dir: %v", err)
	}
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls = %d, want 1", got)
	}
}

// syncBuf is a log sink safe for the scheduler goroutine and the test to share.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func (e *flightEnv) scheduler() *UsageScheduler {
	fp := &fakeProvider{}
	fp.active = provider.Credential{Bytes: append([]byte(nil), goodCred...)}
	u := &UsageScheduler{
		Store:         e.st,
		Provider:      fp,
		Fetcher:       e.fetcher,
		ResolveActive: func(context.Context) (store.Account, bool, error) { return e.acct, true, nil },
	}
	u.defaults()
	return u
}

func (e *flightEnv) putSnapshot(t *testing.T, at time.Time) {
	t.Helper()
	if err := e.st.PutLimits(context.Background(), e.acct.ID, provider.Limits{Source: "oauth", FetchedAt: at}); err != nil {
		t.Fatal(err)
	}
}

// The lock file sits beside the database, one per account, so uninstall finds
// it with the app's other files; an in-memory store has none.
func TestUsageLockPath_BesideDatabase(t *testing.T) {
	env := newFlightEnv(t)
	path, ok := usageLockPath(env.st, 7)
	if !ok || path != filepath.Join(filepath.Dir(env.st.Path), "usage-7.lock") {
		t.Fatalf("usageLockPath = %q, %v", path, ok)
	}
	if got := UsageLockPaths(env.st.Path); len(got) != 0 {
		t.Fatalf("lock files before any fetch = %v", got)
	}
	if _, err := env.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	want, _ := usageLockPath(env.st, env.acct.ID)
	if got := UsageLockPaths(env.st.Path); len(got) != 1 || got[0] != want {
		t.Fatalf("UsageLockPaths = %v, want [%s]", got, want)
	}
	if _, ok := usageLockPath(openStore(t), 1); ok {
		t.Fatal("an in-memory store must not get a lock path")
	}
}

// The attempt line never carries the account label or email, even when the
// error text wraps them.
func TestUsageFlight_ErrorLineRedactsIdentity(t *testing.T) {
	buf := &syncBuf{}
	SetLogWriter(buf)
	t.Cleanup(func() { SetLogWriter(nil) })
	env := newFlightEnv(t)
	ctx := WithUsageTrigger(context.Background(), TriggerPopover)

	// No stash for this account, so the fetch fails with an error that quotes
	// the label.
	acct, err := env.st.CreateAccount(ctx, store.Account{Label: "jane.doe@example.com", Email: "jane.doe@example.com", KeyringRef: "ref-missing"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshAccountUsage(ctx, env.st, env.fetcher, &claude.TokenRefresher{}, acct); err == nil {
		t.Fatal("refresh without a stash must fail")
	} else if !strings.Contains(err.Error(), "jane.doe@example.com") {
		t.Fatalf("test premise: error should quote the label, got %v", err)
	}

	var line string
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "usage fetch") && strings.Contains(l, "outcome=error") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no error attempt line in log:\n%s", buf.String())
	}
	if strings.Contains(line, "jane.doe") || strings.Contains(line, "example.com") {
		t.Errorf("attempt line leaks the identity: %s", line)
	}
	if !strings.Contains(line, "trigger=popover") || !strings.Contains(line, "account_id=") {
		t.Errorf("attempt line lost its fields: %s", line)
	}
}

// redactIdentity masks the quoted label and whole email-shaped tokens, and
// leaves everything else alone. Labels and emails here are fabricated.
func TestRedactIdentity(t *testing.T) {
	cases := []struct {
		name  string
		acct  store.Account
		msg   string
		want  string
		leaks []string
	}{
		{"quoted label and emails", store.Account{Label: "work", Email: "me@example.com"},
			`read stash for "work": denied for other@example.org; me@example.com`,
			`read stash for "<account>": denied for <email>; <email>`, []string{"work", "example"}},
		{"numeric label keeps status codes", store.Account{Label: "2"},
			`unexpected status 502 after 2 attempts for "2"`,
			`unexpected status 502 after 2 attempts for "<account>"`, nil},
		{"word label keeps longer words", store.Account{Label: "work"},
			`network unreachable for "work"`, `network unreachable for "<account>"`, nil},
		{"label inside an email leaves no tail", store.Account{Label: "jane"},
			`denied for jane@janecorp.dev`, `denied for <email>`, []string{"janecorp", "dev"}},
		{"domain-word label inside an email", store.Account{Label: "janecorp"},
			`denied for jane@janecorp.dev`, `denied for <email>`, []string{"jane", "dev"}},
		{"label with quotes", store.Account{Label: `my "main"`},
			fmt.Sprintf("read stash for %q: denied", `my "main"`),
			`read stash for "<account>": denied`, []string{"main"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := redactIdentity(c.acct, c.msg)
			if got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
			for _, l := range c.leaks {
				if strings.Contains(got, l) {
					t.Errorf("still has %q: %s", l, got)
				}
			}
		})
	}
}

// Cancelling while queued behind another fetch returns promptly with the
// context error and makes no request.
func TestUsageFlight_CancelWhileWaitingForLock(t *testing.T) {
	buf := &syncBuf{}
	SetLogWriter(buf)
	t.Cleanup(func() { SetLogWriter(nil) })
	env := newFlightEnv(t)
	lockPath, _ := usageLockPath(env.st, env.acct.ID)
	held, err := filelock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	old := usageFlightWait
	usageFlightWait = time.Minute // would hang the test if cancel were ignored
	t.Cleanup(func() { usageFlightWait = old })

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	start := time.Now()
	_, err = env.refresh(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("cancel took %v to take effect", d)
	}
	if got := env.calls.Load(); got != 0 {
		t.Fatalf("HTTP calls = %d, want 0", got)
	}
	if !strings.Contains(buf.String(), "outcome=error") {
		t.Errorf("cancelled wait left no attempt line:\n%s", buf.String())
	}
	// The lock is still held by the other holder, not leaked or stolen.
	if _, err := filelock.TryAcquire(lockPath); !errors.Is(err, filelock.ErrLocked) {
		t.Fatalf("lock after cancel: %v, want still held", err)
	}
}

// A snapshot stamped in the future (clock stepped back) counts as stale, so
// timer ticks fetch and repair it instead of waiting for the clock.
func TestFetchGate_FutureSnapshotIsStale(t *testing.T) {
	env := newFlightEnv(t)
	ctx := context.Background()
	env.putSnapshot(t, time.Now().Add(3*time.Hour))
	if skip := fetchGate(ctx, env.st, env.acct, time.Now(), 270*time.Second); skip != nil {
		t.Fatalf("gate withheld a future-stamped snapshot: %+v", skip)
	}
	u := env.scheduler()
	if err := u.tick(ctx, timerFloorAge, TriggerTimer); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls = %d, want 1", got)
	}
}

// A timer tick skipped as fresh still lets auto-swap and the notifier look at
// the snapshot another process stored.
func TestUsageScheduler_FreshSkipRunsAfterFetch(t *testing.T) {
	env := newFlightEnv(t)
	u := env.scheduler()
	var afterFetch atomic.Int32
	u.AfterFetch = func(context.Context, string) { afterFetch.Add(1) }
	env.putSnapshot(t, time.Now().Add(-10*time.Second))

	var skip *RefreshSkippedError
	if err := u.tick(context.Background(), timerFloorAge, TriggerTimer); !errors.As(err, &skip) || skip.Reason != SkipFresh {
		t.Fatalf("tick: err = %v, want fresh skip", err)
	}
	if got := afterFetch.Load(); got != 1 {
		t.Fatalf("AfterFetch calls = %d, want 1", got)
	}
	if got := env.calls.Load(); got != 0 {
		t.Fatalf("HTTP calls = %d, want 0", got)
	}
}

// Run, after a fresh skip, wakes when the snapshot comes of age instead of
// sleeping a whole interval, and runs AfterFetch at the skip.
func TestUsageScheduler_RunWakesAfterFreshSkip(t *testing.T) {
	buf := &syncBuf{}
	SetLogWriter(buf)
	t.Cleanup(func() { SetLogWriter(nil) })
	env := newFlightEnv(t)
	clk := newFakeClock()
	usageClock = clk.Now
	u := env.scheduler()
	u.clock = clk
	u.Baseline = 2 * time.Second // first tick at 2s; timer floor 1.9s
	u.SpeedupInterval = time.Second
	u.Jitter = 100 * time.Millisecond
	u.minInterval = time.Millisecond
	var afterFetch atomic.Int32
	u.AfterFetch = func(context.Context, string) { afterFetch.Add(1) }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = u.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	clk.waitArmed(t) // the boot timer

	// A foreign refresh at 0.5s: 1.5s old at the first tick, 0.4s short of the floor.
	clk.Advance(500 * time.Millisecond)
	env.putSnapshot(t, clk.Now())

	clk.Advance(1500 * time.Millisecond) // the boot tick, at 2s
	clk.waitArmed(t)
	if !strings.Contains(buf.String(), "outcome=skip-fresh") {
		t.Fatalf("first tick did not skip as fresh:\n%s", buf.String())
	}
	if afterFetch.Load() != 1 || env.calls.Load() != 0 {
		t.Fatalf("after the skip: AfterFetch=%d calls=%d, want 1 and 0", afterFetch.Load(), env.calls.Load())
	}
	// A whole interval would be about 2s out; the wake is 0.4s to 0.6s out.
	if rem := clk.remaining(); rem > time.Second {
		t.Fatalf("next tick is %v out, want the short wake after the snapshot comes of age", rem)
	}
	clk.Advance(clk.remaining())
	clk.waitArmed(t)
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls after the wake = %d, want 1 (woke when the snapshot came of age)", got)
	}
}

// A lock timeout made no request: Run retries soon and leaves the API backoff
// alone, instead of logging an API error and doubling it.
func TestUsageScheduler_RunLockTimeoutKeepsBackoff(t *testing.T) {
	buf := &syncBuf{}
	SetLogWriter(buf)
	t.Cleanup(func() { SetLogWriter(nil) })
	env := newFlightEnv(t)
	lockPath, _ := usageLockPath(env.st, env.acct.ID)
	held, err := filelock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	old := usageFlightWait
	usageFlightWait = 50 * time.Millisecond
	t.Cleanup(func() { usageFlightWait = old })

	clk := newFakeClock()
	u := env.scheduler()
	u.clock = clk
	u.Baseline = 200 * time.Millisecond
	u.Jitter = 10 * time.Millisecond
	u.minInterval = time.Millisecond // keep the 1s clamp from hiding the backoff
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = u.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	clk.waitArmed(t) // the boot timer
	clk.Advance(u.Baseline)
	clk.waitArmed(t) // the tick timed out on the held lock and rearmed
	out := buf.String()
	if !strings.Contains(out, "retry_in=30s") {
		t.Fatalf("no lock-timeout retry line:\n%s", out)
	}
	if strings.Contains(out, "usage fetch error") {
		t.Errorf("a lock timeout was handled as an API error:\n%s", out)
	}
	if got := env.calls.Load(); got != 0 {
		t.Fatalf("HTTP calls = %d, want 0", got)
	}
	if rem := clk.remaining(); (rem - keychainRetryInterval).Abs() > u.Jitter {
		t.Fatalf("next wake is %v out, want %v", rem, keychainRetryInterval)
	}

	// The kept backoff only shows on the next API error: one doubling of Baseline.
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	env.status.Store(http.StatusInternalServerError)
	clk.Advance(clk.remaining())
	clk.waitArmed(t)
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls after the retry = %d, want 1", got)
	}
	if rem := clk.remaining(); (rem - 2*u.Baseline).Abs() > u.Jitter {
		t.Fatalf("backoff after the next API error is %v, want %v", rem, 2*u.Baseline)
	}
}
