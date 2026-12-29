package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/japananh/aimonitor/internal/provider"
	"github.com/japananh/aimonitor/internal/provider/claude"
	"github.com/japananh/aimonitor/internal/secret"
	"github.com/japananh/aimonitor/internal/store"
)

// goodCred is a syntactically-valid Claude OAuth blob the fetcher can
// extract a token from. The token value doesn't matter — the test
// server doesn't verify, it just responds with a canned payload.
var goodCred = []byte(`{"claudeAiOauth":{"accessToken":"sk-test"}}`)

func TestUsageScheduler_TickOnce_HappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"five_hour":  {"utilization": 50.0, "resets_at": "2026-05-31T23:00:00Z"},
			"seven_day":  {"utilization": 20.0, "resets_at": "2026-06-07T00:00:00Z"}
		}`))
	}))
	defer srv.Close()

	st := openStore(t)
	acct, err := st.CreateAccount(context.Background(), store.Account{Label: "p", KeyringRef: "ref"})
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}

	fp := &fakeProvider{}
	fp.active = provider.Credential{Bytes: append([]byte(nil), goodCred...)}

	u := &UsageScheduler{
		Store:    st,
		Provider: fp,
		Fetcher:  &claude.UsageFetcher{BaseURL: srv.URL, HTTP: srv.Client()},
		ResolveActive: func(_ context.Context) (store.Account, bool, error) {
			return acct, true, nil
		},
	}
	if err := u.tickOnce(context.Background()); err != nil {
		t.Fatalf("tickOnce: %v", err)
	}
	got, err := st.GetLimits(context.Background(), acct.ID)
	if err != nil {
		t.Fatalf("GetLimits: %v", err)
	}
	if got.FiveHourPct != 50.0 || got.SevenDayPct != 20.0 {
		t.Errorf("limits = %+v", got)
	}
	if got.Source != "oauth" {
		t.Errorf("source = %q want oauth", got.Source)
	}
}

// TestUsageScheduler_Kick_TriggersImmediateFetch: a receive on Kick makes Run
// fetch the active account's usage out of band, instead of waiting out the
// interval — the fix for #52 (a switched-in account showed stale usage until
// the next scheduled tick). Baseline is 1h and the boot fetch is 3s away, so a
// fetch observed within the sub-3s deadline can only be the kick's doing.
func TestUsageScheduler_Kick_TriggersImmediateFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
			"five_hour": {"utilization": 33.0, "resets_at": "2026-05-31T23:00:00Z"},
			"seven_day": {"utilization": 5.0,  "resets_at": "2026-06-07T00:00:00Z"}
		}`))
	}))
	defer srv.Close()

	st := openStore(t)
	acct, err := st.CreateAccount(context.Background(), store.Account{Label: "p", KeyringRef: "ref"})
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}
	fp := &fakeProvider{active: provider.Credential{Bytes: append([]byte(nil), goodCred...)}}

	kick := make(chan struct{}, 1)
	u := &UsageScheduler{
		Store:    st,
		Provider: fp,
		Fetcher:  &claude.UsageFetcher{BaseURL: srv.URL, HTTP: srv.Client()},
		Baseline: time.Hour, // only a Kick can fetch within the test window
		Kick:     kick,
		ResolveActive: func(context.Context) (store.Account, bool, error) {
			return acct, true, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = u.Run(ctx) }()

	kick <- struct{}{} // buffered — held until Run's select is ready

	// The boot fetch is 3s out; a fetch landing before then is the kick's.
	deadline := time.After(2500 * time.Millisecond)
	for {
		if lim, err := st.GetLimits(ctx, acct.ID); err == nil && lim.FiveHourPct == 33.0 {
			return // kick fetched and persisted — pass
		}
		select {
		case <-deadline:
			t.Fatal("kick did not trigger a fetch before the boot tick")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestUsageScheduler_TickOnce_NoActive(t *testing.T) {
	// When ResolveActive reports no active account, tickOnce returns nil
	// and never hits HTTP — verifies background daemon does not poll
	// Anthropic before the user has added any accounts.
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer srv.Close()

	st := openStore(t)
	u := &UsageScheduler{
		Store:    st,
		Provider: &fakeProvider{},
		Fetcher:  &claude.UsageFetcher{BaseURL: srv.URL, HTTP: srv.Client()},
		ResolveActive: func(_ context.Context) (store.Account, bool, error) {
			return store.Account{}, false, nil
		},
	}
	if err := u.tickOnce(context.Background()); err != nil {
		t.Fatalf("tickOnce: %v", err)
	}
	if called {
		t.Errorf("HTTP server should not have been called when no active account")
	}
}

func TestUsageScheduler_TickOnce_AuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired", http.StatusUnauthorized)
	}))
	defer srv.Close()

	st := openStore(t)
	acct, _ := st.CreateAccount(context.Background(), store.Account{Label: "p", KeyringRef: "ref"})
	fp := &fakeProvider{}
	fp.active = provider.Credential{Bytes: append([]byte(nil), goodCred...)}

	u := &UsageScheduler{
		Store:    st,
		Provider: fp,
		Fetcher:  &claude.UsageFetcher{BaseURL: srv.URL, HTTP: srv.Client()},
		ResolveActive: func(_ context.Context) (store.Account, bool, error) {
			return acct, true, nil
		},
	}
	err := u.tickOnce(context.Background())
	if !claude.IsAuthError(err) {
		t.Errorf("want UsageAuthError, got %v", err)
	}
}

// When RefreshActive is wired, a 401 on the first fetch must trigger a
// forced refresh and a retry rather than failing the tick — the recovery
// path that replaces the old permanent halt. The fake server 401s once
// then succeeds, standing in for "stale access token → refresh → valid".
func TestUsageScheduler_TickOnce_AuthError_RefreshRecovers(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "expired", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{
			"five_hour": {"utilization": 33.0, "resets_at": "2026-05-31T23:00:00Z"},
			"seven_day": {"utilization": 10.0, "resets_at": "2026-06-07T00:00:00Z"}
		}`))
	}))
	defer srv.Close()

	st := openStore(t)
	acct, _ := st.CreateAccount(context.Background(), store.Account{Label: "p", KeyringRef: "ref"})
	fp := &fakeProvider{}
	fp.active = provider.Credential{Bytes: append([]byte(nil), goodCred...)}

	var forcedRefresh bool
	u := &UsageScheduler{
		Store:    st,
		Provider: fp,
		Fetcher:  &claude.UsageFetcher{BaseURL: srv.URL, HTTP: srv.Client()},
		ResolveActive: func(_ context.Context) (store.Account, bool, error) {
			return acct, true, nil
		},
		RefreshActive: func(_ context.Context, _ store.Account, force bool) (provider.Credential, error) {
			if force {
				forcedRefresh = true
			}
			return provider.Credential{Bytes: append([]byte(nil), goodCred...)}, nil
		},
	}
	if err := u.tickOnce(context.Background()); err != nil {
		t.Fatalf("tickOnce should recover via refresh, got: %v", err)
	}
	if !forcedRefresh {
		t.Errorf("expected a forced refresh (force=true) after the 401")
	}
	got, err := st.GetLimits(context.Background(), acct.ID)
	if err != nil {
		t.Fatalf("GetLimits: %v", err)
	}
	if got.FiveHourPct != 33.0 {
		t.Errorf("limits after recovery = %+v, want 5h=33", got)
	}
}

// A dead refresh token surfaces as TokenRefreshExpiredError from the
// refresh attempt, which tickOnce must propagate unchanged so Run can
// classify it (back off hourly, never latch).
func TestUsageScheduler_TickOnce_RefreshExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "expired", http.StatusUnauthorized)
	}))
	defer srv.Close()

	st := openStore(t)
	acct, _ := st.CreateAccount(context.Background(), store.Account{Label: "p", KeyringRef: "ref"})
	fp := &fakeProvider{}
	fp.active = provider.Credential{Bytes: append([]byte(nil), goodCred...)}

	u := &UsageScheduler{
		Store:    st,
		Provider: fp,
		Fetcher:  &claude.UsageFetcher{BaseURL: srv.URL, HTTP: srv.Client()},
		ResolveActive: func(_ context.Context) (store.Account, bool, error) {
			return acct, true, nil
		},
		RefreshActive: func(_ context.Context, _ store.Account, force bool) (provider.Credential, error) {
			if force {
				return provider.Credential{}, &claude.TokenRefreshExpiredError{Status: http.StatusUnauthorized}
			}
			// Proactive read returns the (stale) live credential unchanged.
			return provider.Credential{Bytes: append([]byte(nil), goodCred...)}, nil
		},
	}
	err := u.tickOnce(context.Background())
	if !claude.IsRefreshExpired(err) {
		t.Errorf("want TokenRefreshExpiredError, got %v", err)
	}
}

func TestUsageScheduler_Jittered(t *testing.T) {
	u := &UsageScheduler{Jitter: 10 * time.Second}
	u.defaults()
	base := 60 * time.Second
	for i := 0; i < 100; i++ {
		got := u.jittered(base)
		if got < base-u.Jitter || got > base+u.Jitter {
			t.Fatalf("jittered(60s)=%v outside [50s, 70s]", got)
		}
	}
}

func TestUsageScheduler_Jittered_MinClamp(t *testing.T) {
	// A pathologically short base + a wide jitter should clamp at 1s
	// rather than producing zero/negative durations.
	u := &UsageScheduler{Jitter: 10 * time.Second}
	u.defaults()
	for i := 0; i < 100; i++ {
		got := u.jittered(100 * time.Millisecond)
		if got < time.Second {
			t.Fatalf("jittered should clamp to >= 1s, got %v", got)
		}
	}
}

func TestDoubleCapped(t *testing.T) {
	cases := []struct {
		in, cap, want time.Duration
	}{
		{300 * time.Second, 1 * time.Hour, 600 * time.Second},
		{30 * time.Minute, 1 * time.Hour, 1 * time.Hour},
		{45 * time.Minute, 1 * time.Hour, 1 * time.Hour},
	}
	for _, c := range cases {
		got := doubleCapped(c.in, c.cap)
		if got != c.want {
			t.Errorf("doubleCapped(%v, %v) = %v want %v", c.in, c.cap, got, c.want)
		}
	}
}

// successInterval must speed up not only when the active account is near its
// limit (pct >= SpeedupAtPct) but also whenever a swap is armed — even below
// the threshold — so the grace deadline isn't a full baseline interval late.
// When auto-swap is stuck (no target) the pct speed-up is dropped: that 60 s
// cadence on an exhausted pool is what drove the 2026-09 429 loop.
func TestUsageScheduler_SuccessInterval(t *testing.T) {
	u := &UsageScheduler{}
	u.defaults() // SpeedupAtPct=90, Baseline=300s, SpeedupInterval=60s

	cases := []struct {
		name    string
		pct     float64
		known   bool
		pending bool
		stuck   bool
		want    time.Duration
	}{
		{"below threshold, no pending", 50, true, false, false, u.Baseline},
		{"below threshold, pending", 50, true, true, false, u.SpeedupInterval},
		{"at/above threshold, no pending", 95, true, false, false, u.SpeedupInterval},
		{"at/above threshold, pending", 95, true, true, false, u.SpeedupInterval},
		{"pct unknown, no pending", 0, false, false, false, u.Baseline},
		{"pct unknown, pending", 0, false, true, false, u.SpeedupInterval},
		{"at/above threshold, stuck", 100, true, false, true, u.Baseline},
		{"below threshold, stuck", 50, true, false, true, u.Baseline},
	}
	for _, c := range cases {
		if got := u.successInterval(c.pct, c.known, c.pending, c.stuck); got != c.want {
			t.Errorf("%s: successInterval(%v,%v,%v,%v) = %v, want %v",
				c.name, c.pct, c.known, c.pending, c.stuck, got, c.want)
		}
	}
}

// runSchedulerFor runs Run for d of fake time and returns how many times
// ResolveActive was called, i.e. how many ticks fired.
func runSchedulerFor(t *testing.T, st *store.Store, resolveErr error, d time.Duration) int {
	t.Helper()
	var calls atomic.Int32
	clk := newFakeClock()
	u := &UsageScheduler{
		Store:       st,
		Provider:    &fakeProvider{},
		Fetcher:     &claude.UsageFetcher{},
		Baseline:    20 * time.Millisecond,
		MaxBackoff:  40 * time.Millisecond,
		Jitter:      time.Millisecond,
		minInterval: time.Millisecond,
		clock:       clk,
		ResolveActive: func(context.Context) (store.Account, bool, error) {
			calls.Add(1)
			return store.Account{}, false, resolveErr
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = u.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	clk.waitArmed(t) // the boot timer
	const step = 5 * time.Millisecond
	for elapsed := time.Duration(0); elapsed < d; elapsed += step {
		if clk.Advance(step) > 0 {
			clk.waitArmed(t) // the tick ran and rearmed
		}
	}
	return int(calls.Load())
}

// A keychain that cannot be read made no API request, so it must not feed the
// API backoff: the 01:18 DNS failure and the 14:29 keychain blip both ended up
// as multi-minute usage blackouts. The retry waits keychainRetryInterval
// (30s), so within the test window exactly one tick fires.
func TestUsageScheduler_TransientKeychainFailureRetriesSoonNotBackoff(t *testing.T) {
	st := openStore(t)
	down := fmt.Errorf("active credential: %w", &secret.ReadError{Service: "svc", Account: "acct", Reason: "timed out after 5s"})

	if got := runSchedulerFor(t, st, down, 400*time.Millisecond); got != 1 {
		t.Errorf("keychain failure ticks = %d, want 1 (next retry is 30s away, not on the API backoff)", got)
	}
}

// Control: any other error still takes the exponential-backoff path, which
// at these settings re-ticks within tens of milliseconds.
func TestUsageScheduler_OtherErrorsStillBackOff(t *testing.T) {
	st := openStore(t)

	if got := runSchedulerFor(t, st, errors.New("list accounts: boom"), 400*time.Millisecond); got < 3 {
		t.Errorf("generic error ticks = %d, want several (backoff path unchanged)", got)
	}
}
