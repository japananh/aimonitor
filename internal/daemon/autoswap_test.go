package daemon

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/japananh/aimonitor/internal/provider"
	"github.com/japananh/aimonitor/internal/store"
)

// fakeSwitcher records Switch calls instead of actually moving credentials.
// Lets AutoSwapper tests verify the trigger logic without touching the
// keychain or the OAuth token endpoint.
type fakeSwitcher struct {
	switched []string
	err      error
}

func (f *fakeSwitcher) Switch(_ context.Context, label string) error {
	if f.err != nil {
		return f.err
	}
	f.switched = append(f.switched, label)
	return nil
}

// withAutoSwapStubs returns an AutoSwapper backed by a fakeSwitcher so
// tests can assert which labels were chosen as candidates without
// touching the real keychain or OAuth endpoint.
//
// Returns the fakeSwitcher (for assertions) and the fakeProvider (for
// setting active credential bytes).
func withAutoSwapStubs(t *testing.T, s *store.Store) (*AutoSwapper, *fakeSwitcher, *fakeProvider) {
	t.Helper()
	fp := &fakeProvider{}
	fsw := &fakeSwitcher{}
	a := &AutoSwapper{
		Store:    s,
		Provider: fp,
		Switcher: fsw,
		// No-op notifier so tests never spawn osascript.
		Notify: func(_, _ string) {},
	}
	return a, fsw, fp
}

// immediateSwap disables the grace window for tests that assert the swap
// fires on the first MaybeSwap call.
func immediateSwap(t *testing.T, s *store.Store) {
	t.Helper()
	if err := s.PutSetting(context.Background(), SettingsKeyAutoSwapGrace, "0"); err != nil {
		t.Fatal(err)
	}
}

// B: candidate selection must prefer an account with FRESH, known low usage
// over accounts whose usage is stale or unknown — even though those would
// look "lower" if trusted naively (stale 5% < fresh 10%, unknown = 0%). With
// no just-in-time refresh wired, stale/unknown are last-resort only.
func TestAutoSwap_PrefersFreshKnownCandidate(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "r0"})
	freshLow, _ := s.CreateAccount(ctx, store.Account{Label: "fresh-low", KeyringRef: "r1"})
	staleLow, _ := s.CreateAccount(ctx, store.Account{Label: "stale-low", KeyringRef: "r2"})
	_, _ = s.CreateAccount(ctx, store.Account{Label: "unknown", KeyringRef: "r3"})

	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 90})   // over threshold, fresh
	_ = s.PutLimits(ctx, freshLow.ID, provider.Limits{FiveHourPct: 10}) // fresh, low
	// Deceptively lower, but two hours old → must NOT be trusted over fresh-low.
	_ = s.PutLimits(ctx, staleLow.ID, provider.Limits{FiveHourPct: 5, FetchedAt: time.Now().Add(-2 * time.Hour)})
	// "unknown" has no limits row at all.

	a, fsw, _ := withAutoSwapStubs(t, s)
	immediateSwap(t, s) // grace 0: fire on first call
	// RefreshUsage left nil — selection must rely on stored data only.

	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped {
		t.Fatalf("expected a swap (active 90%% >= 80%% threshold)")
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "fresh-low" {
		t.Errorf("switched to %v, want [fresh-low] — must prefer fresh-known over stale/unknown", fsw.switched)
	}
}

// A candidate parked after a 429 must be excluded even when its stored usage
// is the lowest of all — it would just 429 again on use. Here the cooled
// account has the best headroom (5%) but is parked; the swap must pick the
// available-but-warmer account (40%) instead.
func TestAutoSwap_SkipsCooledCandidate(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	cooled, _ := s.CreateAccount(ctx, store.Account{Label: "cooled", KeyringRef: "ref-c"})
	warm, _ := s.CreateAccount(ctx, store.Account{Label: "warm", KeyringRef: "ref-w"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, cooled.ID, provider.Limits{FiveHourPct: 5}) // best headroom…
	_ = s.PutLimits(ctx, warm.ID, provider.Limits{FiveHourPct: 40})  // …but only this one is usable
	// Park the low-usage account for the next hour.
	if err := s.SetCooldown(ctx, cooled.ID, time.Now().Add(time.Hour), "rate-limited (429)"); err != nil {
		t.Fatal(err)
	}
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped {
		t.Fatalf("expected a swap (active 95%% over threshold)")
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "warm" {
		t.Errorf("switched to %v, want [warm] — cooled candidate must be excluded", fsw.switched)
	}
}

// An account the user barred as a swap target (issue #13,
// auto_swap.excluded_account_ids) must never be switched to — even with the
// lowest usage of all. Here the excluded account has the best headroom (5%)
// but is off-limits; the swap must pick the allowed account (40%).
func TestAutoSwap_SkipsExcludedTarget(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	excluded, _ := s.CreateAccount(ctx, store.Account{Label: "excluded", KeyringRef: "ref-e"})
	warm, _ := s.CreateAccount(ctx, store.Account{Label: "warm", KeyringRef: "ref-w"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, excluded.ID, provider.Limits{FiveHourPct: 5}) // best headroom…
	_ = s.PutLimits(ctx, warm.ID, provider.Limits{FiveHourPct: 40})    // …but only this one is allowed
	if err := s.PutSetting(ctx, SettingsKeyAutoSwapExcluded, strconv.FormatInt(excluded.ID, 10)); err != nil {
		t.Fatal(err)
	}
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped {
		t.Fatalf("expected a swap (active 95%% over threshold)")
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "warm" {
		t.Errorf("switched to %v, want [warm] — excluded target must be skipped", fsw.switched)
	}
}

// When every other account is excluded as a swap target, there is no candidate
// and no swap fires — the active account stays put even over threshold.
func TestAutoSwap_NoSwapWhenAllTargetsExcluded(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	other, _ := s.CreateAccount(ctx, store.Account{Label: "other", KeyringRef: "ref-o"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, other.ID, provider.Limits{FiveHourPct: 5})
	if err := s.PutSetting(ctx, SettingsKeyAutoSwapExcluded, strconv.FormatInt(other.ID, 10)); err != nil {
		t.Fatal(err)
	}
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped || len(fsw.switched) != 0 {
		t.Errorf("expected no swap (only target is excluded), got swapped=%v switched=%v", swapped, fsw.switched)
	}
}

// When the ONLY account with headroom is one the user excluded, the "no
// candidate" notification must name it so the user knows the exclusion (not
// exhaustion) is what's blocking the swap. Active is over threshold, the one
// allowed alternative is worse, and the account with real headroom is excluded.
func TestAutoSwap_NoCandidateNotifNamesExcludedHeadroom(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	worse, _ := s.CreateAccount(ctx, store.Account{Label: "worse", KeyringRef: "ref-w"})
	excluded, _ := s.CreateAccount(ctx, store.Account{Label: "be-three", KeyringRef: "ref-h"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, worse.ID, provider.Limits{FiveHourPct: 98})    // allowed, but worse → not a candidate
	_ = s.PutLimits(ctx, excluded.ID, provider.Limits{FiveHourPct: 10}) // real headroom, but excluded
	if err := s.PutSetting(ctx, SettingsKeyAutoSwapExcluded, strconv.FormatInt(excluded.ID, 10)); err != nil {
		t.Fatal(err)
	}
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	var notifTitle, notifBody string
	a.Notify = func(title, body string) { notifTitle, notifBody = title, body }

	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped || len(fsw.switched) != 0 {
		t.Fatalf("expected no swap, got swapped=%v switched=%v", swapped, fsw.switched)
	}
	if notifTitle != "Switch account manually" {
		t.Errorf("want the manual-switch title, got %q", notifTitle)
	}
	// Body must name the excluded reserve, tell the user to switch by hand, and
	// convey that the whole auto-switch pool (not just the active account) is out.
	if !strings.Contains(notifBody, "be-three") ||
		!strings.Contains(notifBody, "by hand") ||
		!strings.Contains(notifBody, "auto-switch account has headroom") {
		t.Errorf("notification must name the excluded reserve, say to switch by hand, and note the pool is out; got %q", notifBody)
	}
}

// When the active account is exhausted (>=100%) and the only headroom is on an
// excluded account, the exhausted bypass re-evaluates the swap decision every
// tick. The manual-switch notification must be de-duped — fire once per stuck
// episode, not on every tick — or it spams the user.
func TestAutoSwap_NoCandidateNotif_DedupedWhileExhausted(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	reserve, _ := s.CreateAccount(ctx, store.Account{Label: "reserve", KeyringRef: "ref-r"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 100}) // exhausted → bypass re-evals each tick
	_ = s.PutLimits(ctx, reserve.ID, provider.Limits{FiveHourPct: 10}) // headroom, but excluded
	if err := s.PutSetting(ctx, SettingsKeyAutoSwapExcluded, strconv.FormatInt(reserve.ID, 10)); err != nil {
		t.Fatal(err)
	}
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	clock := time.Now()
	a.Now = func() time.Time { return clock }
	var notes []string
	a.Notify = func(title, _ string) { notes = append(notes, title) }

	for i := 0; i < 3; i++ {
		if _, err := a.MaybeSwap(ctx, "active"); err != nil {
			t.Fatalf("MaybeSwap tick %d: %v", i, err)
		}
	}
	if len(fsw.switched) != 0 {
		t.Fatalf("must never swap to an excluded account; switched=%v", fsw.switched)
	}
	if len(notes) != 1 {
		t.Fatalf("manual-switch notification must fire once per stuck episode, got %d ticks notified: %v", len(notes), notes)
	}
	if notes[0] != "Switch account manually" {
		t.Errorf("want the manual-switch title, got %q", notes[0])
	}
}

// An exhausted (>=100%) active account must swap away IMMEDIATELY — bypassing
// both the post-swap cooldown and the grace window — because it can't serve
// requests. This is the "BE1 hit 5h 100% but didn't switch" fix.
func TestAutoSwap_ExhaustedBypassesCooldownAndGrace(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "r-a"})
	cool, _ := s.CreateAccount(ctx, store.Account{Label: "cool", KeyringRef: "r-c"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 100}) // exhausted
	_ = s.PutLimits(ctx, cool.ID, provider.Limits{FiveHourPct: 10})

	a, fsw, _ := withAutoSwapStubs(t, s)
	// Inside the post-swap cooldown, and grace left at its 60s default — neither
	// must stop an exhausted account from being rescued.
	a.cooldownUntil = a.now().Add(time.Minute)

	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped || len(fsw.switched) != 1 || fsw.switched[0] != "cool" {
		t.Fatalf("exhausted active must swap now despite cooldown+grace; swapped=%v switched=%v", swapped, fsw.switched)
	}
}

func TestAutoSwap_BelowThreshold_NoSwap(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	acct, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref"})
	_ = s.PutLimits(ctx, acct.ID, provider.Limits{FiveHourPct: 50})

	a, _, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped {
		t.Errorf("expected no swap (50%% < 80%% default threshold)")
	}
}

func TestAutoSwap_AboveThreshold_PicksLowest(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	low, _ := s.CreateAccount(ctx, store.Account{Label: "low", KeyringRef: "ref-l"})
	mid, _ := s.CreateAccount(ctx, store.Account{Label: "mid", KeyringRef: "ref-m"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, low.ID, provider.Limits{FiveHourPct: 10})
	_ = s.PutLimits(ctx, mid.ID, provider.Limits{FiveHourPct: 40})
	immediateSwap(t, s) // grace=0 → fire on first tick

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped {
		t.Fatalf("expected swap (active 95%% > 80%% threshold)")
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "low" {
		t.Errorf("Switcher.Switch called with %v, want [\"low\"]", fsw.switched)
	}
}

// Candidates are judged RELATIVE to the active account: even when both are
// over the threshold, an account with lower utilization on the binding
// window is still a win (it has more remaining headroom).
func TestAutoSwap_RelativeHeadroom_SwapsEvenWhenCandidateOverThreshold(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	other, _ := s.CreateAccount(ctx, store.Account{Label: "other", KeyringRef: "ref-o"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 90})
	_ = s.PutLimits(ctx, other.ID, provider.Limits{FiveHourPct: 85})
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped || len(fsw.switched) != 1 || fsw.switched[0] != "other" {
		t.Errorf("85%% beats 90%% on the binding window — want switch to other; swapped=%v switched=%v", swapped, fsw.switched)
	}
}

// When no account is lower than the active on the binding window, there is
// nothing to gain — stay put and notify.
func TestAutoSwap_AllNearLimit_NoSwap(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	other, _ := s.CreateAccount(ctx, store.Account{Label: "other", KeyringRef: "ref-o"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 90})
	_ = s.PutLimits(ctx, other.ID, provider.Limits{FiveHourPct: 95}) // hotter than active
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	var notes []string
	a.Notify = func(title, _ string) { notes = append(notes, title) }
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped || len(fsw.switched) != 0 {
		t.Errorf("no candidate beats active on the binding window — should not swap; got %v", fsw.switched)
	}
	if len(notes) != 1 || notes[0] != "No account to switch to" {
		t.Errorf("want the all-accounts-near-limit notification, got %v", notes)
	}
}

// The 2026-06-04 live regression: active hot on 5h; the only "better on
// the binding window" candidate is DEAD at 100% weekly. Switching to it is
// useless (and ping-pongs straight back) — pick the healthy account even
// though its binding-window pct is higher, and never the exhausted one.
func TestAutoSwap_NeverSwitchesIntoExhaustedAccount(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "gem3", KeyringRef: "ref-a"})
	dead, _ := s.CreateAccount(ctx, store.Account{Label: "gem1", KeyringRef: "ref-d"})
	healthy, _ := s.CreateAccount(ctx, store.Account{Label: "gem2", KeyringRef: "ref-h"})
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	clock := time.Now()
	a.Now = func() time.Time { return clock }
	// FetchedAt pinned to the mock clock so the rows stay "fresh" at both
	// phases (a wall-clock FetchedAt would look stale after the advance).
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95, SevenDayPct: 50, FetchedAt: clock})
	_ = s.PutLimits(ctx, dead.ID, provider.Limits{FiveHourPct: 23, SevenDayPct: 100, FetchedAt: clock}) // weekly-dead
	_ = s.PutLimits(ctx, healthy.ID, provider.Limits{FiveHourPct: 96, SevenDayPct: 58, FetchedAt: clock})

	swapped, err := a.MaybeSwap(ctx, "gem3")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	// healthy (96) is NOT lower than active (95) on the binding window and
	// dead is excluded → no candidate, stay put.
	if swapped || len(fsw.switched) != 0 {
		t.Errorf("must not switch into a 100%%-weekly account (or a hotter one); switched=%v", fsw.switched)
	}

	// With a genuinely better healthy candidate, pick it — never the dead
	// one. (Clock past the no-candidate cooldown; rows re-seeded fresh.)
	clock = clock.Add(cooldownAfterExhausted + time.Minute)
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95, SevenDayPct: 50, FetchedAt: clock})
	_ = s.PutLimits(ctx, dead.ID, provider.Limits{FiveHourPct: 23, SevenDayPct: 100, FetchedAt: clock})
	_ = s.PutLimits(ctx, healthy.ID, provider.Limits{FiveHourPct: 40, SevenDayPct: 58, FetchedAt: clock})
	swapped, err = a.MaybeSwap(ctx, "gem3")
	if err != nil {
		t.Fatalf("MaybeSwap 2: %v", err)
	}
	if !swapped || len(fsw.switched) != 1 || fsw.switched[0] != "gem2" {
		t.Errorf("want switch to gem2 (healthy), got %v", fsw.switched)
	}
}

// All non-active accounts exhausted somewhere → nothing to gain, stay put.
func TestAutoSwap_AllCandidatesExhausted_NoSwap(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	d1, _ := s.CreateAccount(ctx, store.Account{Label: "dead-7d", KeyringRef: "ref-1"})
	d2, _ := s.CreateAccount(ctx, store.Account{Label: "dead-5h", KeyringRef: "ref-2"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 90, SevenDayPct: 90})
	_ = s.PutLimits(ctx, d1.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 100})
	_ = s.PutLimits(ctx, d2.ID, provider.Limits{FiveHourPct: 100, SevenDayPct: 10})
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped || len(fsw.switched) != 0 {
		t.Errorf("every candidate is exhausted on a window — must not switch; got %v", fsw.switched)
	}
}

// The Gem-2 regression: weekly (7d) limit nearly exhausted while the 5-hour
// window is quiet. The swap must trigger on the 7-day window.
func TestAutoSwap_WeeklyCapTriggersSwap(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "gem2", KeyringRef: "ref-a"})
	other, _ := s.CreateAccount(ctx, store.Account{Label: "gem3", KeyringRef: "ref-o"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 97})
	_ = s.PutLimits(ctx, other.ID, provider.Limits{FiveHourPct: 20, SevenDayPct: 30})
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "gem2")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped || len(fsw.switched) != 1 || fsw.switched[0] != "gem3" {
		t.Errorf("97%% weekly must trigger a swap to gem3; swapped=%v switched=%v", swapped, fsw.switched)
	}
}

// Regression (2026-06-12): active is weekly-capped (7d at its threshold) with
// low 5h; the only better-on-7d candidate is nearly exhausted on 5h (96%).
// Switching into it trips the 5h threshold immediately and ping-pongs straight
// back (observed live: BE2 7d=80 -> BE1 5h=96, then BE1 -> BE2 minutes later).
// Since the active account isn't exhausted on the binding window, staying put is
// better than the bounce — must NOT swap.
func TestAutoSwap_WeeklyCapped_RejectsCandidateHotOnNonBindingWindow(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "be2", KeyringRef: "ref-a"})
	other, _ := s.CreateAccount(ctx, store.Account{Label: "be1", KeyringRef: "ref-b"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 80})
	_ = s.PutLimits(ctx, other.ID, provider.Limits{FiveHourPct: 96, SevenDayPct: 65})
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "be2")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped || len(fsw.switched) != 0 {
		t.Errorf("must not switch into a 5h-near-exhausted candidate (ping-pong); got %v", fsw.switched)
	}
}

// Continuity (2026-07-23 decision): active is weekly-capped (7d=97%, dead for
// DAYS once it caps) and the only candidates are 5h-hot (but usable, <100%).
// Auto-swap must move to the least-capped usable account to keep `claude`
// running, rather than strand the user waiting hours for a 5h window to cool.
// (This reverses the earlier "stay and wait for 5h recovery" behaviour; that
// prioritized ping-pong-avoidance over continuity, which defeats the point of
// auto-swap.) maxUtil: active=97, hot-a=85, hot-b=90 → switch to hot-a.
func TestAutoSwap_WeeklyCapped_SwitchesIntoLeastCappedUsable(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	hotA, _ := s.CreateAccount(ctx, store.Account{Label: "hot-a", KeyringRef: "ref-b"})
	hotB, _ := s.CreateAccount(ctx, store.Account{Label: "hot-b", KeyringRef: "ref-c"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 97}) // 7d-capped, not exhausted
	_ = s.PutLimits(ctx, hotA.ID, provider.Limits{FiveHourPct: 85, SevenDayPct: 30})   // 5h-hot, max 85
	_ = s.PutLimits(ctx, hotB.ID, provider.Limits{FiveHourPct: 90, SevenDayPct: 20})   // 5h-hot, max 90
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped || len(fsw.switched) != 1 || fsw.switched[0] != "hot-a" {
		t.Errorf("must switch to least-capped usable (hot-a, max 85) rather than strand on a 7d-capped active; got %v", fsw.switched)
	}
}

// The exception to the above: when the active account is EXHAUSTED (>=100%) on
// the binding window it can't serve at all, so escaping into an over-threshold
// (but not exhausted) candidate beats being stranded. No ping-pong risk — the
// account we leave is >=100% and can't be a swap-back target.
func TestAutoSwap_WeeklyExhausted_EscapesInto5hHotCandidate(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	hotA, _ := s.CreateAccount(ctx, store.Account{Label: "hot-a", KeyringRef: "ref-b"})
	hotB, _ := s.CreateAccount(ctx, store.Account{Label: "hot-b", KeyringRef: "ref-c"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 100}) // weekly exhausted
	_ = s.PutLimits(ctx, hotA.ID, provider.Limits{FiveHourPct: 85, SevenDayPct: 30})    // max 85
	_ = s.PutLimits(ctx, hotB.ID, provider.Limits{FiveHourPct: 90, SevenDayPct: 20})    // max 90
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	// Both are over the 5h threshold; pick the more balanced one (hot-a, max 85).
	if !swapped || len(fsw.switched) != 1 || fsw.switched[0] != "hot-a" {
		t.Errorf("exhausted active must escape into the most-balanced candidate (hot-a); swapped=%v switched=%v", swapped, fsw.switched)
	}
}

// An armed swap must NOT cancel when only the 5-hour window recovers — a
// weekly-capped account is still weekly-capped.
func TestAutoSwap_ArmedSwapSurvives5hRecoveryWhileWeeklyCapped(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	low, _ := s.CreateAccount(ctx, store.Account{Label: "low", KeyringRef: "ref-l"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95, SevenDayPct: 92})
	_ = s.PutLimits(ctx, low.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 10})
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapGrace, "60")

	a, fsw, _ := withAutoSwapStubs(t, s)
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return clock }

	// Tick 1: arm.
	if swapped, _ := a.MaybeSwap(ctx, "active"); swapped {
		t.Fatalf("tick1 should arm, not swap")
	}
	// 5h window rolls over but the weekly cap remains.
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 20, SevenDayPct: 92})
	clock = clock.Add(90 * time.Second)

	// Tick 2: still weekly-capped — the armed swap must fire.
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil || !swapped {
		t.Fatalf("weekly still capped — armed swap must fire: swapped=%v err=%v", swapped, err)
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "low" {
		t.Errorf("expected switch to low, got %v", fsw.switched)
	}
}

func TestAutoSwap_Disabled(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	acct, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref"})
	_ = s.PutLimits(ctx, acct.ID, provider.Limits{FiveHourPct: 99})
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapEnabled, "false")

	a, _, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped {
		t.Errorf("auto-swap disabled — should not swap even at 99%%")
	}
}

func TestAutoSwap_CustomThreshold(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	other, _ := s.CreateAccount(ctx, store.Account{Label: "other", KeyringRef: "ref-o"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 55})
	_ = s.PutLimits(ctx, other.ID, provider.Limits{FiveHourPct: 10})
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapThreshold, "50")

	a, _, _ := withAutoSwapStubs(t, s)
	cand, found, _ := a.pickCandidate(ctx, active.ID, provider.Limits{FiveHourPct: 55})
	if !found || cand.Label != "other" {
		t.Errorf("pickCandidate (active max=55): found=%v cand=%v want other", found, cand)
	}
	// The full MaybeSwap will fail at Switcher.Switch since the
	// fakeProvider has no real credential bytes — but the config-read
	// and threshold-check we care about is exercised before that
	// failure. Strictly testing config parsing here:
	enabled, threshold5h, threshold7d, graceSec, err := a.config(ctx)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	if !enabled {
		t.Errorf("expected enabled=true (default)")
	}
	if threshold5h != 50 {
		t.Errorf("threshold5h = %v want 50", threshold5h)
	}
	if threshold7d != DefaultAutoSwapThreshold7d {
		t.Errorf("threshold7d = %v want default %v", threshold7d, DefaultAutoSwapThreshold7d)
	}
	if graceSec != DefaultAutoSwapGraceSec {
		t.Errorf("graceSec = %d want default %d", graceSec, DefaultAutoSwapGraceSec)
	}
}

// The 7-day window has its own threshold: 7d usage between the two
// thresholds triggers only when it crosses the 7d one.
func TestAutoSwap_Separate7dThreshold(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	other, _ := s.CreateAccount(ctx, store.Account{Label: "other", KeyringRef: "ref-o"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 85})
	_ = s.PutLimits(ctx, other.ID, provider.Limits{FiveHourPct: 5, SevenDayPct: 5})
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapThreshold7d, "90") // 85 < 90 → no trigger
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	if swapped, err := a.MaybeSwap(ctx, "active"); err != nil || swapped {
		t.Fatalf("7d 85%% under its 90%% threshold must not swap: swapped=%v err=%v", swapped, err)
	}

	// Crossing the 7d threshold fires even though 5h is quiet.
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 92})
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil || !swapped {
		t.Fatalf("7d 92%% over its 90%% threshold must swap: swapped=%v err=%v", swapped, err)
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "other" {
		t.Errorf("expected switch to other, got %v", fsw.switched)
	}
}

// TestAutoSwap_SwitcherErrorPropagates verifies that a Switcher failure
// surfaces from MaybeSwap as an error and is not silently swallowed.
// Important because the daemon logs MaybeSwap errors via stderr —
// swallowing them would hide token-refresh failures from the operator.
func TestAutoSwap_SwitcherErrorPropagates(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	other, _ := s.CreateAccount(ctx, store.Account{Label: "other", KeyringRef: "ref-o"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, other.ID, provider.Limits{FiveHourPct: 10})

	immediateSwap(t, s) // skip grace so the switch (and its error) fires now

	a, fsw, _ := withAutoSwapStubs(t, s)
	fsw.err = errors.New("boom")

	_, err := a.MaybeSwap(ctx, "active")
	if err == nil {
		t.Fatalf("expected error from MaybeSwap when Switcher fails")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error %v should wrap Switcher's error", err)
	}
}

// Parsing-edge test: bad values fall back to defaults silently.
func TestAutoSwap_BadConfigValues(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapEnabled, "notabool")
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapThreshold, "999")
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapThreshold7d, "-5")

	_ = s.PutSetting(ctx, SettingsKeyAutoSwapGrace, "notanint")

	a, _, _ := withAutoSwapStubs(t, s)
	enabled, threshold5h, threshold7d, graceSec, err := a.config(ctx)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	if enabled != DefaultAutoSwapEnabled {
		t.Errorf("enabled fallback failed: got %v", enabled)
	}
	if threshold5h != DefaultAutoSwapThreshold5h {
		t.Errorf("threshold5h fallback failed: got %v (parsed=%q)", threshold5h, strconv.FormatFloat(threshold5h, 'f', -1, 64))
	}
	if threshold7d != DefaultAutoSwapThreshold7d {
		t.Errorf("threshold7d fallback failed: got %v", threshold7d)
	}
	if graceSec != DefaultAutoSwapGraceSec {
		t.Errorf("graceSec fallback failed: got %d", graceSec)
	}
}

func TestAutoSwap_GraceArmsThenFires(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	low, _ := s.CreateAccount(ctx, store.Account{Label: "low", KeyringRef: "ref-l"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, low.ID, provider.Limits{FiveHourPct: 10})
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapGrace, "60")

	a, fsw, _ := withAutoSwapStubs(t, s)
	var notes []string
	a.Notify = func(title, _ string) { notes = append(notes, title) }
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return clock }

	// Tick 1: arm, notify, do NOT swap.
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil || swapped {
		t.Fatalf("tick1: swapped=%v err=%v, want armed-not-swapped", swapped, err)
	}
	if len(fsw.switched) != 0 {
		t.Errorf("tick1 should not have switched, got %v", fsw.switched)
	}
	if len(notes) != 1 {
		t.Errorf("tick1 should post one notification, got %v", notes)
	}

	// Tick 2 still inside grace: still no swap.
	clock = clock.Add(30 * time.Second)
	if swapped, _ := a.MaybeSwap(ctx, "active"); swapped {
		t.Errorf("tick2 (30s, inside 60s grace) should not swap")
	}

	// Tick 3 past the deadline: fire.
	clock = clock.Add(40 * time.Second) // now 70s after arm
	swapped, err = a.MaybeSwap(ctx, "active")
	if err != nil || !swapped {
		t.Fatalf("tick3 (past grace): swapped=%v err=%v, want swapped", swapped, err)
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "low" {
		t.Errorf("expected one switch to low, got %v", fsw.switched)
	}
}

func TestAutoSwap_GraceCancelledWhenActiveDropsBelowThreshold(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	low, _ := s.CreateAccount(ctx, store.Account{Label: "low", KeyringRef: "ref-l"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, low.ID, provider.Limits{FiveHourPct: 10})
	_ = s.PutSetting(ctx, SettingsKeyAutoSwapGrace, "60")

	a, fsw, _ := withAutoSwapStubs(t, s)
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return clock }

	// Tick 1: arm.
	if swapped, _ := a.MaybeSwap(ctx, "active"); swapped {
		t.Fatalf("tick1 should arm, not swap")
	}
	// Active resets below threshold (window rolled over).
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 20})
	clock = clock.Add(90 * time.Second) // well past the deadline

	// Tick 2: pending must be cancelled, no swap even though the deadline passed.
	if swapped, err := a.MaybeSwap(ctx, "active"); err != nil || swapped {
		t.Fatalf("armed swap should cancel when active drops below threshold: swapped=%v err=%v", swapped, err)
	}
	if len(fsw.switched) != 0 {
		t.Errorf("no switch should have fired, got %v", fsw.switched)
	}
}

// Reset-awareness (#1): a candidate that just rolled over its window still
// reads a stale-high pct (100%) while inside the FetchedAt freshness window.
// Because its reset_at is now in the past, the JIT refresh must re-fetch it so
// it's selected on real post-reset headroom — not skipped-as-fresh and then
// excluded as exhausted. Without the fix, no candidate is found and no swap
// fires.
func TestAutoSwap_RefreshesResetCrossedCandidate(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	base := time.Date(2026, 6, 18, 12, 0, 0, 0, time.UTC)

	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "r0"})
	reset, _ := s.CreateAccount(ctx, store.Account{Label: "just-reset", KeyringRef: "r1"})

	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 90, FetchedAt: base})
	// Fresh by FetchedAt, but its 5h window reset a minute ago → stored 100% stale.
	_ = s.PutLimits(ctx, reset.ID, provider.Limits{
		FiveHourPct: 100, FetchedAt: base, FiveHourResetAt: base.Add(-time.Minute),
	})

	a, fsw, _ := withAutoSwapStubs(t, s)
	a.Now = func() time.Time { return base }
	immediateSwap(t, s)
	// JIT refresh returns real post-reset headroom (0%) with a future reset.
	a.RefreshUsage = func(ctx context.Context, acct store.Account) (provider.Limits, error) {
		lim := provider.Limits{
			AccountID: acct.ID, FiveHourPct: 0, SevenDayPct: 0, FetchedAt: base,
			FiveHourResetAt: base.Add(5 * time.Hour), SevenDayResetAt: base.Add(7 * 24 * time.Hour),
		}
		_ = s.PutLimits(ctx, acct.ID, lim)
		return lim, nil
	}

	if _, err := a.MaybeSwap(ctx, "active"); err != nil {
		t.Fatal(err)
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "just-reset" {
		t.Fatalf("expected swap to just-reset (refreshed to 0%%), got %v", fsw.switched)
	}
}

// Reset-awareness (#2): same just-reset candidate, but no refresh is possible
// (RefreshUsage nil — e.g. an expired refresh token). The stale 100% must NOT
// exclude it as exhausted; a reset-crossed snapshot drops to the uncertain
// (last-resort) tier and is still selectable, so the swap off the exhausted
// active account still happens. Without the fix it's excluded → no swap.
func TestAutoSwap_ResetCrossedCandidateSelectableWithoutRefresh(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	base := time.Date(2026, 6, 18, 12, 0, 0, 0, time.UTC)

	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "r0"})
	reset, _ := s.CreateAccount(ctx, store.Account{Label: "just-reset", KeyringRef: "r1"})

	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 100, FetchedAt: base}) // exhausted
	_ = s.PutLimits(ctx, reset.ID, provider.Limits{
		FiveHourPct: 100, FetchedAt: base, FiveHourResetAt: base.Add(-time.Minute),
	})

	a, fsw, _ := withAutoSwapStubs(t, s)
	a.Now = func() time.Time { return base }
	immediateSwap(t, s)
	// RefreshUsage left nil → no JIT refresh; selection falls back to stored data.

	if _, err := a.MaybeSwap(ctx, "active"); err != nil {
		t.Fatal(err)
	}
	if len(fsw.switched) != 1 || fsw.switched[0] != "just-reset" {
		t.Fatalf("expected swap to just-reset via uncertain tier, got %v", fsw.switched)
	}
}

// Tier-1 ranking: among candidates that beat the active on BOTH windows, the
// winner is the one with the MOST overall headroom — lowest max(5h, 7d) — not
// merely the lowest binding-window pct. Here the binding window is 5h: "lowest
// 5h" would pick low5 (5h=10) but its 7d=70 leaves little weekly headroom;
// balanced (5h=30, 7d=20) has more overall room (max 30 < max 70) and must win.
func TestAutoSwap_Tier1PicksMostOverallHeadroom(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	low5, _ := s.CreateAccount(ctx, store.Account{Label: "low5", KeyringRef: "ref-l"})
	balanced, _ := s.CreateAccount(ctx, store.Account{Label: "balanced", KeyringRef: "ref-b"})
	// Active over the 5h threshold (binding window = 5h), high on both.
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95, SevenDayPct: 78})
	// Both beat active on BOTH windows → both tier 1.
	_ = s.PutLimits(ctx, low5.ID, provider.Limits{FiveHourPct: 10, SevenDayPct: 70})     // lowest 5h, but max=70
	_ = s.PutLimits(ctx, balanced.ID, provider.Limits{FiveHourPct: 30, SevenDayPct: 20}) // max=30 → most overall headroom
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped || len(fsw.switched) != 1 || fsw.switched[0] != "balanced" {
		t.Errorf("tier1 must pick most overall headroom (balanced, max 30), got swapped=%v switched=%v", swapped, fsw.switched)
	}
}

// After a no-candidate tick, the engine arms the no-candidate cooldown
// (cooldownAfterExhausted) so it doesn't recompute — and re-notify — every
// tick while nothing has headroom. A second tick inside that window (active
// still over threshold, clock unmoved) must stay suppressed and NOT re-notify.
func TestAutoSwap_NoCandidateSetsCooldown(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	hot, _ := s.CreateAccount(ctx, store.Account{Label: "hot", KeyringRef: "ref-o"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 90})
	_ = s.PutLimits(ctx, hot.ID, provider.Limits{FiveHourPct: 95}) // hotter than active → no candidate
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return clock }
	var notes int
	a.Notify = func(_, _ string) { notes++ }

	// Tick 1: no candidate → notify once and arm the cooldown.
	if swapped, err := a.MaybeSwap(ctx, "active"); err != nil || swapped {
		t.Fatalf("tick1: swapped=%v err=%v, want no swap", swapped, err)
	}
	if notes != 1 {
		t.Fatalf("tick1 should notify once, got %d", notes)
	}

	// Tick 2 well inside the cooldown: even though active is still over
	// threshold, the cooldown suppresses re-evaluation — no second notification.
	clock = clock.Add(cooldownAfterExhausted / 2)
	if swapped, err := a.MaybeSwap(ctx, "active"); err != nil || swapped {
		t.Fatalf("tick2: swapped=%v err=%v, want no swap", swapped, err)
	}
	if notes != 1 {
		t.Errorf("no-candidate cooldown should suppress the second tick; notifications=%d want 1", notes)
	}
	if len(fsw.switched) != 0 {
		t.Errorf("no switch should ever fire, got %v", fsw.switched)
	}
}

// The normal anti-thrash guard: after a swap fires, the post-swap cooldown
// (cooldownAfterSwap, 5 min) suppresses re-arming so the freshly-active
// account's limits can be re-fetched before it's judged again. A tick inside
// that window — even with a now-hot active and a healthy candidate — must NOT
// swap again. (Distinct from the exhausted-bypass case: here the active is hot
// but under 100%, so the cooldown holds.)
func TestAutoSwap_PostSwapCooldownSuppressesReArm(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	low, _ := s.CreateAccount(ctx, store.Account{Label: "low", KeyringRef: "ref-l"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, low.ID, provider.Limits{FiveHourPct: 10})
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return clock }

	// Tick 1: swap fires (grace disabled) and arms the post-swap cooldown.
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil || !swapped {
		t.Fatalf("tick1: swapped=%v err=%v, want swap", swapped, err)
	}
	if len(fsw.switched) != 1 {
		t.Fatalf("tick1 should switch once, got %v", fsw.switched)
	}

	// Tick 2 inside the 5-min cooldown: active still hot (<100%), a healthy
	// candidate exists — but the cooldown must suppress a second swap.
	clock = clock.Add(cooldownAfterSwap - time.Minute)
	if swapped, err := a.MaybeSwap(ctx, "active"); err != nil || swapped {
		t.Fatalf("tick2 inside cooldown: swapped=%v err=%v, want suppressed", swapped, err)
	}
	if len(fsw.switched) != 1 {
		t.Errorf("post-swap cooldown should suppress re-arming; switched=%v want one switch total", fsw.switched)
	}

	// Tick 3 past the cooldown: the still-hot active swaps again.
	clock = clock.Add(2 * time.Minute) // now past cooldownAfterSwap
	if swapped, err := a.MaybeSwap(ctx, "active"); err != nil || !swapped {
		t.Fatalf("tick3 past cooldown: swapped=%v err=%v, want swap", swapped, err)
	}
	if len(fsw.switched) != 2 {
		t.Errorf("past cooldown the hot active should swap again; switched=%v", fsw.switched)
	}
}

// While a swap is armed (grace window not yet elapsed) HasPending must report
// true, so the UsageScheduler keeps polling at the speed-up cadence and the
// grace deadline fires promptly instead of a full baseline interval late.
func TestAutoSwap_HasPendingWhileArmed(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "r-a"})
	cand, _ := s.CreateAccount(ctx, store.Account{Label: "cand", KeyringRef: "r-c"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95})
	_ = s.PutLimits(ctx, cand.ID, provider.Limits{FiveHourPct: 10})
	// Default grace (60s, no immediateSwap) so the swap ARMS without firing.

	a, fsw, _ := withAutoSwapStubs(t, s)
	if a.HasPending() {
		t.Fatal("HasPending should be false before any decision")
	}
	swapped, err := a.MaybeSwap(ctx, "active")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped || len(fsw.switched) != 0 {
		t.Fatalf("should arm (grace>0), not fire; got swapped=%v switched=%v", swapped, fsw.switched)
	}
	if !a.HasPending() {
		t.Error("HasPending should be true while a swap is armed")
	}
}

// The 2026-07-23 live incident: active BE3's 5h is nearly exhausted (99%) but
// not yet 100%; every non-excluded target is 5h-healthy but OVER the 7d
// threshold (weekly-warm); the one account with full headroom is excluded.
// Auto-swap must still move to the least-capped usable target (lowest maxUtil)
// rather than strand the user (who had to switch by hand). max: be2=88, be1=92
// → be2.
func TestAutoSwap_SwitchesToLeastCappedWhenTargetsWeeklyWarm(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	be3, _ := s.CreateAccount(ctx, store.Account{Label: "be3", KeyringRef: "r3"})
	be2, _ := s.CreateAccount(ctx, store.Account{Label: "be2", KeyringRef: "r2"})
	be1, _ := s.CreateAccount(ctx, store.Account{Label: "be1", KeyringRef: "r1"})
	bo, _ := s.CreateAccount(ctx, store.Account{Label: "bo", KeyringRef: "r0"})
	_ = s.PutLimits(ctx, be3.ID, provider.Limits{FiveHourPct: 99, SevenDayPct: 57}) // active, 5h near-exhausted
	_ = s.PutLimits(ctx, be2.ID, provider.Limits{FiveHourPct: 9, SevenDayPct: 88})  // usable, max 88
	_ = s.PutLimits(ctx, be1.ID, provider.Limits{FiveHourPct: 3, SevenDayPct: 92})  // usable, max 92
	_ = s.PutLimits(ctx, bo.ID, provider.Limits{FiveHourPct: 0, SevenDayPct: 64})   // most headroom…
	// …but excluded from auto-swap, mirroring the incident config.
	if err := s.PutSetting(ctx, SettingsKeyAutoSwapExcluded, strconv.FormatInt(bo.ID, 10)); err != nil {
		t.Fatal(err)
	}
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "be3")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if !swapped || len(fsw.switched) != 1 || fsw.switched[0] != "be2" {
		t.Errorf("want swap to be2 (lowest maxUtil among usable targets); got %v", fsw.switched)
	}
}

// Anti–ping-pong: once we've moved onto the least-capped account, the reverse
// decision must NOT switch back. With be2 active (5h=9, 7d=88, max 88), every
// other account has a HIGHER maxUtil (be3=99, be1=92), so none is strictly less
// capped — nothing qualifies and we stay. maxUtil is a total order, so there's
// no immediate cycle.
func TestAutoSwap_NoSwapBackAfterMaxUtilSwitch(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	be2, _ := s.CreateAccount(ctx, store.Account{Label: "be2", KeyringRef: "r2"})
	be3, _ := s.CreateAccount(ctx, store.Account{Label: "be3", KeyringRef: "r3"})
	be1, _ := s.CreateAccount(ctx, store.Account{Label: "be1", KeyringRef: "r1"})
	_ = s.PutLimits(ctx, be2.ID, provider.Limits{FiveHourPct: 9, SevenDayPct: 88}) // active (just switched to)
	_ = s.PutLimits(ctx, be3.ID, provider.Limits{FiveHourPct: 99, SevenDayPct: 57})
	_ = s.PutLimits(ctx, be1.ID, provider.Limits{FiveHourPct: 3, SevenDayPct: 92})
	immediateSwap(t, s)

	a, fsw, _ := withAutoSwapStubs(t, s)
	swapped, err := a.MaybeSwap(ctx, "be2")
	if err != nil {
		t.Fatalf("MaybeSwap: %v", err)
	}
	if swapped || len(fsw.switched) != 0 {
		t.Errorf("must not swap back — no account has a strictly lower maxUtil than be2's 88; got %v", fsw.switched)
	}
}

// An account with no 5h window must not read as "0% used = most headroom"
// when the active account is capped on 5h: it is judged on its worst reported
// window (7d), and ranked by that.
func TestAutoSwap_AbsentFiveHourIsNotFreeHeadroom(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	active, _ := s.CreateAccount(ctx, store.Account{Label: "active", KeyringRef: "ref-a"})
	weekly, _ := s.CreateAccount(ctx, store.Account{Label: "weekly-only", KeyringRef: "ref-w"})
	real5, _ := s.CreateAccount(ctx, store.Account{Label: "real5", KeyringRef: "ref-r"})
	_ = s.PutLimits(ctx, active.ID, provider.Limits{FiveHourPct: 95, SevenDayPct: 20})
	_ = s.PutLimits(ctx, weekly.ID, provider.Limits{NoFiveHour: true, SevenDayPct: 80})
	_ = s.PutLimits(ctx, real5.ID, provider.Limits{FiveHourPct: 30, SevenDayPct: 10})

	a, _, _ := withAutoSwapStubs(t, s)
	activeLim, _ := s.GetLimits(ctx, active.ID)
	cand, found, err := a.pickCandidate(ctx, active.ID, activeLim)
	if err != nil || !found || cand.Label != "real5" {
		t.Fatalf("want real5 (max 30) over weekly-only (7d 80), got found=%v cand=%+v err=%v", found, cand, err)
	}
}

// An absent 5h on the ACTIVE account never arms a swap by itself, and the
// weekly window still drives it.
func TestAutoSwap_ActiveWithoutFiveHour(t *testing.T) {
	lim := provider.Limits{NoFiveHour: true, SevenDayPct: 95}
	w, pct, _ := bindingWindow(lim, 90, 90)
	if w != window7d || pct != 95 {
		t.Errorf("binding = %v %v, want 7-day 95", w, pct)
	}
	quiet := provider.Limits{NoFiveHour: true, SevenDayPct: 10}
	if quiet.MaxUtil() != 10 || windowUtil(quiet, window5h) != 10 {
		t.Errorf("absent 5h must fall back to 7d: max=%v w5=%v", quiet.MaxUtil(), windowUtil(quiet, window5h))
	}
	if windowResetCrossed(provider.Limits{NoFiveHour: true, FiveHourResetAt: time.Now().Add(-time.Hour)}, time.Now()) {
		t.Errorf("an absent window's stale reset must be ignored")
	}
}
