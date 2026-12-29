package daemon

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
	t.Setenv("AIMONITOR_USAGE_LOCK_DIR", t.TempDir())
	t.Cleanup(func() { usageClock = time.Now })

	ctx := context.Background()
	st := openStore(t)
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
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = env.refresh(context.Background())
		}()
	}
	wg.Wait()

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

// Spamming the manual refresh inside the freshness window costs one call.
func TestUsageFlight_SpamRefreshMakesOneCall(t *testing.T) {
	env := newFlightEnv(t)
	for range 10 {
		_, _ = env.refresh(context.Background())
	}
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls = %d, want 1", got)
	}
}

// A 429 with Retry-After blocks every later call until the cooldown expires,
// then the account is fetched again.
func TestUsageFlight_RetryAfterBlocksUntilExpiry(t *testing.T) {
	env := newFlightEnv(t)
	env.status.Store(http.StatusTooManyRequests)
	env.retry = "120"
	start := time.Now()
	usageClock = func() time.Time { return start }

	if _, err := env.refresh(context.Background()); !claude.IsThrottledError(err) {
		t.Fatalf("first refresh err = %v, want a 429", err)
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
	held, err := filelock.Acquire(usageLockPath(env.acct.ID))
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

	t.Setenv("AIMONITOR_USAGE_LOCK_DIR", "/nonexistent/dir/for/locks")
	if _, err := env.refresh(context.Background()); err != nil {
		t.Fatalf("refresh with unusable lock dir: %v", err)
	}
	if got := env.calls.Load(); got != 1 {
		t.Fatalf("HTTP calls = %d, want 1", got)
	}
}
