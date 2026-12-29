package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/japananh/aimonitor/internal/provider"
	"github.com/japananh/aimonitor/internal/provider/claude"
	"github.com/japananh/aimonitor/internal/secret"
	"github.com/japananh/aimonitor/internal/store"
)

// keychainRetryInterval is the wait before the next tick after the keychain
// could not be read. No API call is made on that path, so it is not subject to
// the Baseline floor; the keyring itself rate-limits the real retries.
const keychainRetryInterval = 30 * time.Second

// UsageScheduler periodically calls Anthropic's /api/oauth/usage endpoint
// for the *active* account and persists the result to the oauth_usage
// table. Inactive accounts are not fetched in the background — the
// menu-bar widget triggers an on-demand fetch when the popover opens
// (throttled, separately).
//
// The scheduling discipline is the load-bearing safety property here.
// Anthropic's abuse classifiers flag account-level traffic that looks
// machine-generated, and a misbehaving aimonitor build that pings
// /api/oauth/usage every few seconds could trigger an account ban. The
// following invariants protect against that:
//
//   - **Baseline ≥ 300 s.** Five minutes between background fetches per
//     account. Far below any plausible bot threshold.
//   - **Jitter ± 30 s.** Each fetch lands at baseline ± uniform(-30s, +30s).
//     Periodic clock-aligned traffic is one of the cheapest patterns to
//     detect; jitter destroys that signal.
//   - **Speedup only at high utilization.** Drop to 60 s baseline (still
//     jittered) only while the active account's 5-hour utilization is
//     ≥ 90 %. Below that the user has nothing they need to react to in
//     under five minutes.
//   - **Exponential backoff on errors, capped at 1 hour.** Any 4xx or 5xx
//     doubles the next interval. A buggy build cannot accidentally
//     hammer the API; the worst case is one fetch per hour.
//
//   - **One fetch in flight per account, across processes.** Every fetch
//     path (this scheduler, CLI refreshes, auto-swap) goes through
//     withUsageFlight: a per-account file lock, with the gate re-checked
//     under it. A timer tick also skips an account whose snapshot is younger
//     than the cadence's shortest gap (timerFloor), so a manual refresh
//     moments earlier is not repeated.
//
// Token-auth outcomes are handled without ever permanently halting:
//   - **401 triggers a refresh, not a halt.** An expired access token is
//     refreshed in place via the account's refresh token (under the switch
//     lock, after a cache-bypassed re-read so we defer to whatever Claude
//     Code or another tool last wrote) and the fetch is retried. Only a
//     401 that survives a fresh access token, or a rejected *refresh*
//     token, backs the schedule off to the 1-hour cap — and even then it
//     keeps retrying hourly, so usage self-heals once a valid token
//     reappears (the user re-runs `claude`, or re-adds the account).
//   - **429 parks the account** (see recordThrottle): Retry-After when
//     sent, else a cooldown that doubles per strike up to 1 h and is not
//     reset by one success in between. Every fetch path honours it.
//
// Nothing is fetched while the active account sits at a limit that has not
// reset (the number cannot change), and the speed-up cadence is dropped
// while auto-swap has no target (polling faster cannot help).
type UsageScheduler struct {
	Store    *store.Store
	Provider provider.Provider
	Fetcher  *claude.UsageFetcher

	// Baseline is the normal interval between fetches for an account
	// below SpeedupAtPct utilization. Default 300 s.
	Baseline time.Duration

	// SpeedupAtPct is the 5-hour utilization (0..100) at or above which
	// the scheduler switches to SpeedupInterval. Default 90.
	SpeedupAtPct float64

	// SpeedupInterval is the interval used while at or above
	// SpeedupAtPct. Default 60 s.
	SpeedupInterval time.Duration

	// MaxBackoff caps the exponential backoff applied after errors.
	// Default 1 h.
	MaxBackoff time.Duration

	// Jitter is the maximum absolute offset added to each scheduled
	// interval. The actual offset is uniform on [-Jitter, +Jitter].
	// Default 30 s.
	Jitter time.Duration

	// ResolveActive returns the currently-active store.Account, or
	// (_, false, nil) when there is no active account. Optional; the
	// default implementation byte-matches the live keychain blob against
	// every account's stash via claude.RetrieveStash. Tests inject a
	// deterministic version that does not touch the keychain.
	ResolveActive func(ctx context.Context) (store.Account, bool, error)

	// AfterFetch is invoked after each successful fetch with the active
	// account's label and freshly-persisted Limits. Used to trigger the
	// AutoSwapper decision. Nil disables the hook.
	AfterFetch func(ctx context.Context, activeLabel string)

	// SwapPending, when set, reports whether the AutoSwapper has a swap armed
	// and waiting out its grace window. While true the scheduler polls at
	// SpeedupInterval even below SpeedupAtPct, so the grace deadline fires
	// within one speed-up interval instead of a full baseline interval late
	// (a swap can arm below SpeedupAtPct). Nil disables it (tests / no
	// auto-swap). Only consulted on a successful fetch — error backoffs always
	// win, so a pending swap never undercuts a 429 backoff.
	SwapPending func() bool

	// SwapStuck, when set, reports that auto-swap found no target for the
	// over-threshold active account. While true the scheduler never polls
	// faster than Baseline. Nil = never stuck.
	SwapStuck func() bool

	// RefreshActive, when set, ensures the live credential holds a valid
	// access token before each fetch — refreshing it under the switch lock
	// when expired (force=false) or after a 401 (force=true) — and returns
	// the credential now in the live slot, so the fetch uses exactly that
	// blob. Nil disables refresh (tests, or a provider with no token
	// endpoint); tickOnce then reads the live credential directly.
	RefreshActive func(ctx context.Context, acct store.Account, force bool) (provider.Credential, error)

	// Kick, when non-nil, requests an out-of-band fetch: a receive triggers
	// an immediate tick instead of waiting out the current interval. The
	// daemon wires this to the StatusPublisher's active-account-change
	// signal, so a freshly-switched account — manual `aimonitor switch` or an
	// external `claude /login` — has its usage refreshed within seconds
	// rather than after a full baseline interval. Edge-triggered and
	// coalesced by the sender's buffered channel, so a burst of switches
	// collapses to a single pending fetch. Nil disables it (tests, and any
	// provider without the StatusPublisher wired).
	Kick <-chan struct{}

	// minInterval is the floor jittered() applies. Zero means one second;
	// only tests lower it, to observe ticks on a millisecond scale.
	minInterval time.Duration

	// clock is Run's time source; nil means the wall clock. Tests inject a
	// fake to step through the schedule without sleeping.
	clock schedClock

	// rand is seeded per-scheduler so tests can substitute a deterministic
	// source. Default uses the package math/rand/v2 global source.
	rand *rand.Rand
}

// defaults applies the production constants to any field left zero. Lets
// callers construct UsageScheduler{Store: s, Provider: p, Fetcher: f}
// and get the right behaviour without enumerating every knob.
func (u *UsageScheduler) defaults() {
	if u.Baseline == 0 {
		u.Baseline = 300 * time.Second
	}
	if u.SpeedupAtPct == 0 {
		u.SpeedupAtPct = 90
	}
	if u.SpeedupInterval == 0 {
		u.SpeedupInterval = 60 * time.Second
	}
	if u.MaxBackoff == 0 {
		u.MaxBackoff = 1 * time.Hour
	}
	if u.Jitter == 0 {
		u.Jitter = 30 * time.Second
	}
	if u.clock == nil {
		u.clock = realClock{}
	}
	if u.rand == nil {
		u.rand = rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0xa1ec0de))
	}
}

// initialDelay is the wait before the very first fetch. A small fixed
// delay (not the jittered baseline) so the bars populate within seconds
// of daemon start, while still not firing the instant the process comes
// up. Never longer than the baseline.
func (u *UsageScheduler) initialDelay() time.Duration {
	const d = 3 * time.Second
	if u.Baseline < d {
		return u.Baseline
	}
	return d
}

// successInterval picks the poll interval after a SUCCESSFUL fetch: the
// speed-up cadence when the active account is near its limit (pct known and
// >= SpeedupAtPct) OR a swap is armed and waiting out its grace window —
// otherwise that swap, which can arm below SpeedupAtPct, would fire a full
// baseline interval late. Baseline otherwise. Error/backoff intervals are
// chosen by Run's other switch cases and deliberately never reach here, so a
// 429 backoff is never undercut by a pending swap.
// A stuck auto-swap (no target) overrides the pct speed-up: nothing can act
// on a fresher number. A pending swap implies a target, so it still wins.
func (u *UsageScheduler) successInterval(pct float64, pctKnown, pending, stuck bool) time.Duration {
	if pending {
		return u.SpeedupInterval
	}
	if !stuck && pctKnown && pct >= u.SpeedupAtPct {
		return u.SpeedupInterval
	}
	return u.Baseline
}

func (u *UsageScheduler) swapPending() bool { return u.SwapPending != nil && u.SwapPending() }
func (u *UsageScheduler) swapStuck() bool   { return u.SwapStuck != nil && u.SwapStuck() }

// untilInterval is the wait before the next tick when a fetch may not happen
// before `until`: padded by Jitter so the jittered timer never lands early,
// floored at Baseline.
func (u *UsageScheduler) untilInterval(until, now time.Time) time.Duration {
	return max(until.Sub(now)+u.Jitter, u.Baseline)
}

// atLimitInterval is the wait while the active account is at a limit: tick
// at Baseline to re-run the (network-free for this account) swap decision, or
// just after the reset when that comes sooner.
func (u *UsageScheduler) atLimitInterval(until, now time.Time) time.Duration {
	return min(until.Sub(now)+u.Jitter, u.Baseline)
}

// Run blocks until ctx is cancelled, fetching limits for the active
// account on a jittered, error-aware schedule. The first fetch happens
// after a single jittered baseline interval so the daemon doesn't spike
// every Anthropic-bound request at boot.
func (u *UsageScheduler) Run(ctx context.Context) error {
	u.defaults()

	// Fetch soon after start (not after a full baseline interval) so a
	// freshly-launched daemon populates the usage bars within seconds
	// instead of leaving them blank for the first 5 minutes. One request
	// for the active account at boot is not a meaningful spike.
	timer := u.clock.NewTimer(u.initialDelay())
	defer timer.Stop()

	currentBackoff := u.Baseline
	// kicked marks the tick a Kick triggered; it alone gets a freshness floor,
	// so switching back and forth cannot re-fetch the same account rapidly.
	kicked := false

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-u.Kick:
			// The active account changed. Fetch now rather than waiting out
			// the current interval: reset the timer to fire immediately and
			// let the timer.C case do the fetch and reschedule. Drain any
			// pending fire first, per the time.Timer reset contract. (A nil
			// Kick channel never selects, so this case is inert when unwired.)
			if !timer.Stop() {
				select {
				case <-timer.C():
				default:
				}
			}
			timer.Reset(0)
			kicked = true
		case <-timer.C():
			trigger := TriggerTimer
			minAge := timerFloorAge
			if kicked {
				trigger = TriggerKick
				minAge = u.SpeedupInterval
				if u.swapStuck() {
					minAge = u.Baseline
				}
				kicked = false
			}
			err := u.tick(ctx, minAge, trigger)
			var skip *RefreshSkippedError
			var parked *parkedError
			// Every switch case below assigns next (the default via
			// successInterval), so don't pre-seed it — that would be a dead
			// store (ineffassign).
			var next time.Duration
			switch {
			case claude.IsRefreshExpired(err):
				// The refresh token was rejected. This is either a genuinely
				// dead token (user must re-login via `aimonitor add`) or a
				// transient cross-tool rotation race — Claude Code or a second
				// menu-bar app refreshed first, invalidating the token we held.
				// One failure can't tell them apart, so back off to the cap and
				// keep retrying hourly rather than permanently halting: usage
				// self-heals once a valid token reappears, and an hourly retry
				// never looks like abuse.
				currentBackoff = u.MaxBackoff
				next = u.MaxBackoff
				logger.Warn("token refresh rejected; re-login with `aimonitor add` if usage stays blank", "retry_in", next, "err", err)
			case claude.IsAuthError(err):
				// A 401 that survived a forced token refresh — the account
				// looks deauthorized server-side. Back off hard and retry
				// hourly; do not latch.
				currentBackoff = u.MaxBackoff
				next = u.MaxBackoff
				logger.Warn("auth rejected after refresh", "retry_in", next, "err", err)
			case claude.IsThrottledError(err):
				// tick parked the account (Retry-After, else a per-strike
				// doubling cooldown that survives a success); wait it out.
				// The fallbacks only run if the store write failed.
				if errors.As(err, &parked) {
					next = u.untilInterval(parked.until, u.clock.Now())
					currentBackoff = min(max(next, u.Baseline), u.MaxBackoff)
					logger.Warn("usage throttled", "status", 429, "retry_after", retryAfterLog(err), "wait", next)
				} else if ra, ok := claude.ThrottleRetryAfter(err); ok {
					next = clampDuration(ra, u.Baseline, u.MaxBackoff)
					currentBackoff = next
					logger.Warn("usage throttled", "status", 429, "retry_after", ra, "wait", next)
				} else {
					currentBackoff = doubleCapped(currentBackoff, u.MaxBackoff)
					next = currentBackoff
					logger.Warn("usage throttled", "status", 429, "retry_after", "none", "wait", next)
				}
			case errors.As(err, &skip):
				// Withheld without any network call.
				switch skip.Reason {
				case SkipAtLimit:
					next = u.atLimitInterval(skip.Until, u.clock.Now())
				case SkipRateLimited:
					next = u.untilInterval(skip.Until, u.clock.Now())
				case SkipFresh:
					// Another path fetched moments ago; wake once the snapshot
					// is old enough, not a whole interval from now.
					next = max(skip.Until.Sub(u.clock.Now()), 0) + u.Jitter
				default:
					pct, ok := u.activePct(ctx)
					next = u.successInterval(pct, ok, u.swapPending(), u.swapStuck())
				}
			case errors.Is(err, errUsageLockTimeout):
				// Another process held the account's fetch for the whole wait; no
				// request was made here, so the API backoff stays as it was.
				next = keychainRetryInterval
				logger.Warn("usage fetch still in progress elsewhere", "retry_in", next)
			case errors.Is(err, secret.ErrUnavailable):
				// The keychain could not be read, so no request was made: retry
				// soon and leave the API backoff alone. Escalating it would turn a
				// one-second keychain blip into a 10-minute usage blackout. The
				// keyring hook already logged the failure once.
				next = keychainRetryInterval
			case err != nil:
				currentBackoff = doubleCapped(currentBackoff, u.MaxBackoff)
				next = currentBackoff
				logger.Warn("usage fetch error", "backoff", next, "err", err)
			default:
				currentBackoff = u.Baseline
				// Only the ACTIVE account is polled in the background. Inactive
				// accounts are fetched on demand — when the popover opens, and at
				// swap-decision time (refreshStaleCandidates) — not on a
				// continuous round-robin, which would keep hitting Anthropic for
				// shared accounts nobody's looking at. Speed up while the active
				// account is near its limit, or while a swap is armed so its
				// grace deadline fires promptly (it can arm below SpeedupAtPct).
				pct, ok := u.activePct(ctx)
				next = u.successInterval(pct, ok, u.swapPending(), u.swapStuck())
			}
			timer.Reset(u.jittered(next))
		}
	}
}

// timerFloorAge asks tick to use the timer floor for the account it resolves.
const timerFloorAge time.Duration = -1

// timerFloor is the youngest snapshot a timer tick will replace: the
// shortest gap the current cadence can schedule (interval minus jitter). A
// snapshot fresher than that came from another path (manual refresh, CLI,
// another process), and re-fetching it would be a back-to-back duplicate.
func (u *UsageScheduler) timerFloor(ctx context.Context, acct store.Account) time.Duration {
	pct, ok := u.accountPct(ctx, acct)
	return max(u.successInterval(pct, ok, u.swapPending(), u.swapStuck())-u.Jitter, 0)
}

// parkedError is a 429 after which the account was parked until `until`.
type parkedError struct {
	until time.Time
	err   error
}

func (e *parkedError) Error() string { return e.err.Error() }
func (e *parkedError) Unwrap() error { return e.err }

func retryAfterLog(err error) any {
	if ra, ok := claude.ThrottleRetryAfter(err); ok {
		return ra
	}
	return "none"
}

// tickOnce runs one timer-driven fetch cycle (no freshness floor).
func (u *UsageScheduler) tickOnce(ctx context.Context) error { return u.tick(ctx, 0, TriggerTimer) }

// tick runs one fetch cycle. Returns nil on success, *RefreshSkippedError
// when the gate withheld the fetch, the underlying error otherwise. Resolves
// the active account, checks the gate, reads its credential, fetches limits,
// persists.
func (u *UsageScheduler) tick(ctx context.Context, minAge time.Duration, trigger string) error {
	resolve := u.ResolveActive
	if resolve == nil {
		resolve = u.activeAccount
	}
	acct, found, err := resolve(ctx)
	if err != nil {
		return fmt.Errorf("active account: %w", err)
	}
	if !found {
		// No active account yet (e.g. before first `aimonitor add`).
		// Not an error — just nothing to fetch this cycle.
		return nil
	}

	if minAge == timerFloorAge {
		minAge = u.timerFloor(ctx, acct)
	}

	// The gate, credential read and fetch run as one single-flight per account
	// (withUsageFlight), so a parked, at-limit or just-fetched account costs no
	// token refresh or request, and no other process fetches alongside.
	_, err = withUsageFlight(WithUsageTrigger(ctx, trigger), u.Store, acct, minAge, func() (provider.Limits, error) {
		return u.fetchActive(ctx, acct)
	})
	var skip *RefreshSkippedError
	switch {
	case errors.As(err, &skip):
		if (skip.Reason == SkipAtLimit || skip.Reason == SkipFresh) && u.AfterFetch != nil {
			// At limit: the active account can't recover before its reset, but
			// another one might; let auto-swap look. Fresh: another process just
			// stored a snapshot this scheduler never saw; act on it now.
			u.AfterFetch(ctx, acct.Label)
		}
		return skip
	case errors.Is(err, errNoLiveCredential):
		return nil
	case err != nil:
		return err
	}
	if u.AfterFetch != nil {
		// Run synchronously inside the tick — auto-swap should fire before the
		// next interval is scheduled so the next tick can see the new active
		// account. Outside the flight: it may refresh other accounts and switch.
		u.AfterFetch(ctx, acct.Label)
	}
	return nil
}

// fetchActive reads acct's live credential, fetches its limits (one forced
// token refresh and retry on a 401) and persists them. Runs inside the flight.
func (u *UsageScheduler) fetchActive(ctx context.Context, acct store.Account) (provider.Limits, error) {
	cred, err := u.liveCredential(ctx, acct, false)
	if err != nil {
		markRelogin(ctx, u.Store, acct, err)
		return provider.Limits{}, fmt.Errorf("active credential: %w", err)
	}
	// Closure form so the deferred zero covers whatever cred points at when
	// fetchActive returns, including a credential swapped in by the 401 retry.
	defer func() { cred.Zero() }()
	if len(cred.Bytes) == 0 {
		return provider.Limits{}, errNoLiveCredential
	}

	limits, err := u.Fetcher.FetchLimits(ctx, cred)
	if claude.IsAuthError(err) && u.RefreshActive != nil {
		// The live token was rejected even though we didn't refresh it (it
		// looked unexpired, or expiresAt was absent). Force one refresh and
		// retry — recovers a revoked token or a blob with a wrong expiry,
		// without the permanent halt the old code applied on any 401.
		fresh, rerr := u.RefreshActive(ctx, acct, true)
		if rerr != nil {
			markRelogin(ctx, u.Store, acct, rerr)
			return provider.Limits{}, rerr
		}
		cred.Zero()
		cred = fresh
		if len(cred.Bytes) == 0 {
			return provider.Limits{}, errNoLiveCredential
		}
		limits, err = u.Fetcher.FetchLimits(ctx, cred)
	}
	if err != nil {
		// Park the active account too: the CLI/popover refresh paths must see
		// the throttle, and the streak must outlive the next success.
		if until, ok := recordThrottle(ctx, u.Store, acct, err); ok {
			return provider.Limits{}, &parkedError{until: until, err: err}
		}
		return provider.Limits{}, err
	}
	// Clear any cooldown the account carried as a candidate before it became
	// active — a successful active fetch proves it's serving requests again.
	clearThrottle(ctx, u.Store, acct)
	markRelogin(ctx, u.Store, acct, nil) // a healthy fetch clears any re-login flag
	limits.AccountID = acct.ID
	noteAbsentFiveHour(acct.ID, acct.Label, limits)
	if err := u.Store.PutLimits(ctx, acct.ID, limits); err != nil {
		return provider.Limits{}, fmt.Errorf("put limits: %w", err)
	}
	return limits, nil
}

// liveCredential returns the live credential for acct with a valid access
// token. When RefreshActive is wired it refreshes-if-expired under the
// switch lock (force passed through); otherwise it falls back to a direct
// read of the live slot (tests / providers with no token endpoint).
func (u *UsageScheduler) liveCredential(ctx context.Context, acct store.Account, force bool) (provider.Credential, error) {
	if u.RefreshActive != nil {
		return u.RefreshActive(ctx, acct, force)
	}
	return u.Provider.ActiveCredential(ctx)
}

// activeAccount finds the account row whose stashed credential bytes
// equal the bytes currently in the live keychain slot. Returns
// (acct, true, nil) on a match; (_, false, nil) when there is no match
// (fresh install, or external rotation that bypassed aimonitor).
func (u *UsageScheduler) activeAccount(ctx context.Context) (store.Account, bool, error) {
	live, err := u.Provider.ActiveCredential(ctx)
	if err != nil {
		return store.Account{}, false, err
	}
	defer live.Zero()
	if len(live.Bytes) == 0 {
		return store.Account{}, false, nil
	}
	accounts, err := u.Store.ListAccounts(ctx)
	if err != nil {
		return store.Account{}, false, err
	}
	for _, a := range accounts {
		stash, err := claude.RetrieveStash(ctx, a.KeyringRef)
		if err != nil {
			continue
		}
		match := bytes.Equal(stash.Bytes, live.Bytes)
		stash.Zero()
		if match {
			return a, true, nil
		}
	}
	return store.Account{}, false, nil
}

// activePct returns the active account's hotter utilization — the max of
// its 5-hour and 7-day percentages — used to decide whether to switch to
// the high-cadence interval. The 7-day window counts because a weekly-
// capped account arms an auto-swap just like a 5-hour-capped one does.
// Returns (0, false) when there is no persisted data or no active account.
func (u *UsageScheduler) activePct(ctx context.Context) (float64, bool) {
	resolve := u.ResolveActive
	if resolve == nil {
		resolve = u.activeAccount
	}
	acct, found, err := resolve(ctx)
	if err != nil || !found {
		return 0, false
	}
	return u.accountPct(ctx, acct)
}

// accountPct is acct's hotter stored utilization; (0, false) when none.
func (u *UsageScheduler) accountPct(ctx context.Context, acct store.Account) (float64, bool) {
	limits, err := u.Store.GetLimits(ctx, acct.ID)
	if err != nil {
		return 0, false
	}
	return limits.MaxUtil(), true
}

// jittered returns base ± uniform(-Jitter, +Jitter), clamped to a
// minimum of one second so a misconfiguration cannot turn into a tight
// loop.
func (u *UsageScheduler) jittered(base time.Duration) time.Duration {
	if u.Jitter <= 0 {
		return base
	}
	offset := time.Duration(u.rand.Int64N(int64(2*u.Jitter))) - u.Jitter
	out := base + offset
	floor := u.minInterval
	if floor == 0 {
		floor = time.Second
	}
	return max(out, floor)
}

// doubleCapped returns min(d*2, maxDur). Used by exponential backoff.
// Named maxDur instead of `cap` because `cap` is a built-in identifier
// and revive's redefines-builtin-id catches the shadowing.
func doubleCapped(d, maxDur time.Duration) time.Duration {
	doubled := d * 2
	if doubled > maxDur {
		return maxDur
	}
	return doubled
}

// clampDuration constrains d to [lo, hi]. Used to fit a server-provided
// Retry-After into our own polling envelope: never poll faster than the
// baseline, never wait past the backoff cap.
func clampDuration(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}
