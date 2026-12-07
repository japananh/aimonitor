package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/japananh/aimonitor/internal/claudeconfig"
	"github.com/japananh/aimonitor/internal/provider"
	"github.com/japananh/aimonitor/internal/provider/claude"
	"github.com/japananh/aimonitor/internal/store"
)

// Status is the periodic snapshot the daemon publishes to the settings
// table so the menu bar widget (and any other reader) can render live
// state without needing a Unix socket or JSON-RPC server.
//
// The widget polls this row every ~2s. Schema must stay backwards
// compatible across minor releases; widget renders gracefully on
// missing fields.
type Status struct {
	// PublishedAt is the wall-clock at which the daemon wrote this
	// snapshot. Widget shows "stale" if PublishedAt is more than ~15s
	// behind now (daemon probably exited).
	PublishedAt time.Time `json:"published_at"`

	// ActiveLabel is the label of the account currently in the
	// Claude Code-credentials slot (byte-matched). Empty when the
	// daemon could not identify an active account.
	ActiveLabel string `json:"active_label,omitempty"`

	// UsageSinceReset and ObservedBudget come straight from the
	// AutoSwitcher's accumulator. SessionPercent is the percentage
	// the widget renders in the bar.
	UsageSinceReset int64   `json:"usage_since_reset"`
	ObservedBudget  int64   `json:"observed_budget"`
	SessionPercent  float64 `json:"session_percent"`

	// AutoSwitchEnabled mirrors config.AutoSwitch at the time the
	// snapshot was taken. Helps the widget show the right toggle
	// state without re-loading the YAML config itself.
	AutoSwitchEnabled bool `json:"auto_switch_enabled"`

	// LastSwitchAt is when the auto-switcher last fired (zero if
	// never). Used to render the cool-down countdown.
	LastSwitchAt time.Time `json:"last_switch_at,omitempty"`

	// FiveHourPct / SevenDayPct are the active account's OAuth-introspected
	// utilization, fetched on the UsageScheduler's cadence (~300 s with
	// jitter). NO omitempty: a genuine 0% (a fresh, unused account) must be
	// published as 0, not dropped — otherwise the widget can't tell 0% from
	// "no data" and the menu-bar number disappears. The widget gates
	// "has data" on LimitsFetchedAt instead.
	//
	// A pointer: null when the account has no such window (e.g. no 5-hour
	// limit), so the widget hides it instead of showing 0%.
	FiveHourPct *float64 `json:"five_hour_pct"`
	SevenDayPct *float64 `json:"seven_day_pct"`

	// FiveHourResetAt / SevenDayResetAt mirror the above for the reset
	// countdowns. Zero when unknown.
	FiveHourResetAt time.Time `json:"five_hour_reset_at,omitempty"`
	SevenDayResetAt time.Time `json:"seven_day_reset_at,omitempty"`

	// LimitsFetchedAt is when the UsageScheduler last persisted limits for
	// the active account. Widget shows a "~" stale indicator if older
	// than ~2× the baseline interval.
	LimitsFetchedAt time.Time `json:"limits_fetched_at,omitempty"`

	// LastExternalSwitchAt is when the daemon last detected an
	// active-account change it did not perform (another credential
	// manager rewrote the live slot). Zero/absent when never detected.
	LastExternalSwitchAt time.Time `json:"last_external_switch_at,omitempty"`

	// UnknownActiveEmail is the Claude email currently signed into the live
	// slot when it belongs to no account aimonitor manages — another app or
	// a `claude /login` signed into an account we haven't imported. When
	// set, the widget offers to import it. Empty when the active account is
	// known (or nothing is signed in).
	UnknownActiveEmail string `json:"unknown_active_email,omitempty"`
}

// snapshot reads AutoSwitcher fields under its lock so we don't race
// the OnSample path. Pure accessor; no side effects.
func (a *AutoSwitcher) snapshot(activeLabel string) Status {
	a.mu.Lock()
	defer a.mu.Unlock()

	pct := 0.0
	if a.observedBudget > 0 {
		pct = float64(a.usageSinceReset) / float64(a.observedBudget) * 100.0
	}
	return Status{
		PublishedAt:       a.clock(),
		ActiveLabel:       activeLabel,
		UsageSinceReset:   a.usageSinceReset,
		ObservedBudget:    a.observedBudget,
		SessionPercent:    pct,
		AutoSwitchEnabled: a.cfg.AutoSwitch,
		LastSwitchAt:      a.lastSwitchAt,
	}
}

// StatusPublisher writes a Status JSON blob to the settings table every
// Interval. Run() blocks until ctx is cancelled.
type StatusPublisher struct {
	Store    *store.Store
	Auto     *AutoSwitcher
	Interval time.Duration

	// ActiveLabel resolves the currently-active account label. It's a
	// callback because the byte-match logic lives in evaluateAndSwitch
	// (provider.ActiveCredential + stash byte-equal); we don't want to
	// duplicate it here. Empty result is fine.
	ActiveLabel func(ctx context.Context) string

	// ExternalWatch, when set, is fed every resolved label so it can
	// detect active-account changes the daemon didn't perform. Its
	// LastExternalAt feeds Status.LastExternalSwitchAt.
	ExternalWatch *ExternalSwitchWatcher

	// UnknownActiveEmail, when set, returns the email of a live account
	// aimonitor doesn't manage (for the import prompt), or "".
	UnknownActiveEmail func(ctx context.Context) string

	// OnActiveChange, when set, fires each time the resolved active account's
	// ID differs from the previous tick's — i.e. the active account actually
	// switched. It does NOT fire on the first sighting after start (the
	// UsageScheduler's boot fetch already covers that), on a rename (same ID,
	// new label), or on a transient resolution failure (unresolved tick).
	// The daemon wires it to kick the UsageScheduler into an immediate fetch
	// so a switched-in account's usage refreshes in seconds instead of after
	// a full scheduler interval. Argless by design: the scheduler re-resolves
	// the active account itself.
	OnActiveChange func()

	// active-account change tracking for OnActiveChange. Touched only from
	// Run's single publish goroutine, so no lock is needed.
	activeSeen      bool
	lastActiveID    int64
	lastActiveLabel string
}

// Run blocks until ctx is cancelled, publishing a fresh Status row on
// every Interval tick. The first publish happens immediately so a
// just-started widget has data without waiting a full interval.
func (p *StatusPublisher) Run(ctx context.Context) error {
	if p.Interval <= 0 {
		p.Interval = 2 * time.Second
	}
	p.publish(ctx)
	t := time.NewTicker(p.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			p.publish(ctx)
		}
	}
}

func (p *StatusPublisher) publish(ctx context.Context) {
	label := ""
	if p.ActiveLabel != nil {
		label = p.ActiveLabel(ctx)
	}
	// Resolve the active account's ID up front: the external watcher
	// tracks identity by ID (rename-stable), and the limits lookup below
	// reuses the same row.
	var activeAcct store.Account
	activeFound := false
	if label != "" {
		if acct, err := p.Store.GetAccountByLabel(ctx, label); err == nil {
			activeAcct, activeFound = acct, true
		}
	}
	st := p.Auto.snapshot(label)
	if p.ExternalWatch != nil {
		if activeFound {
			p.ExternalWatch.Observe(ctx, activeAcct.ID, label)
		}
		st.LastExternalSwitchAt = p.ExternalWatch.LastExternalAt()
	}
	// Detect an actual active-account switch (by rename-stable ID) and kick
	// the UsageScheduler so the newly-active account's usage refreshes now,
	// not after a full scheduler interval. Only on a resolved tick, so a
	// transient resolution failure never registers as a change.
	if activeFound {
		if p.OnActiveChange != nil && p.activeSeen && activeAcct.ID != p.lastActiveID {
			logger.Info("active account changed; refreshing usage",
				"from", p.lastActiveLabel, "to", label)
			p.OnActiveChange()
		}
		p.activeSeen = true
		p.lastActiveID = activeAcct.ID
		p.lastActiveLabel = label
	}
	if p.UnknownActiveEmail != nil {
		st.UnknownActiveEmail = p.UnknownActiveEmail(ctx)
	}
	if activeFound {
		// Attach the active account's persisted limits to the snapshot.
		// Best-effort: any failure (no limits row yet) leaves the
		// corresponding fields zero — the widget hides bars without
		// data, which is the right "no data" state.
		if l, err := p.Store.GetLimits(ctx, activeAcct.ID); err == nil {
			if !l.NoFiveHour {
				st.FiveHourPct = &l.FiveHourPct
			}
			if !l.NoSevenDay {
				st.SevenDayPct = &l.SevenDayPct
			}
			st.FiveHourResetAt = l.FiveHourResetAt
			st.SevenDayResetAt = l.SevenDayResetAt
			st.LimitsFetchedAt = l.FetchedAt
		} else if !errors.Is(err, store.ErrLimitsNotFound) {
			// Real I/O error (not just "no row yet"): surface
			// it but keep publishing without limits.
			logger.Error("status read limits", "account", label, "err", err)
		}
	}
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	_ = p.Store.PutSetting(ctx, store.SettingsKeyDaemonStatus, string(b))
}

// resolveActiveLabel is the default ActiveLabel resolver for the
// StatusPublisher: it returns the label of the active account, or "" when
// none resolves (fresh install, or an unreadable keyring). resolve is the
// daemon's shared ActiveResolver, so a transient keychain failure keeps
// the last known label.
func resolveActiveLabel(resolve func(ctx context.Context) (store.Account, bool, error)) func(ctx context.Context) string {
	return func(ctx context.Context) string {
		// Drop the cached live-slot blob before resolving. A `switch` performed
		// by a separate `aimonitor` process rewrites the live slot without
		// invalidating THIS daemon's cache, so a cached read would keep
		// resolving the pre-switch account for up to the cache TTL (~5s) — the
		// lag the widget shows as a slow "Switching…". Invalidating here makes
		// a cross-process switch visible on the next 2s publish tick. Only the
		// live slot is dropped; the multi-account stash sweep keeps its cache. (#92)
		claude.InvalidateActiveCache()
		acct, found, err := resolve(ctx)
		if err != nil || !found {
			return ""
		}
		return acct.Label
	}
}

// ResolveActiveAccount finds the currently-active account. It is shared by
// the StatusPublisher (for the displayed label) and the UsageScheduler (for
// the account to fetch usage against), so both agree on "active".
//
// It byte-matches the live credential against each stash FIRST: an exact
// match is authoritative — a stash equals the live blob only when they are
// genuinely the same credential, so this never returns a wrong account.
// Byte-match's sole failure is a false negative: when Claude Code (or
// another tool on the same account) refreshes the live token, the live blob
// no longer equals any stash and the match misses.
//
// Only then does it fall back to identity: ~/.claude.json's oauthAccount
// email + organization, matched against the accounts table. Identity is
// unaffected by token rotation, so it fills byte-match's false-negative gap
// — without the false-positive risk an identity-first order would carry (a
// stale claude.json could otherwise attribute one account's live tokens to
// another).
//
// Returns (_, false, nil) when neither method resolves an account.
func ResolveActiveAccount(ctx context.Context, st *store.Store, p provider.Provider, cc *claudeconfig.Store) (store.Account, bool, error) {
	acct, found, _, err := resolveActive(ctx, st, p, cc)
	return acct, found, err
}

// resolveActive is ResolveActiveAccount plus liveEmpty: true when the live
// slot holds no credential at all (item absent), as opposed to holding one
// that matches no managed account. ActiveResolver needs the difference.
func resolveActive(ctx context.Context, st *store.Store, p provider.Provider, cc *claudeconfig.Store) (acct store.Account, found, liveEmpty bool, err error) {
	live, err := p.ActiveCredential(ctx)
	if err != nil {
		return store.Account{}, false, false, fmt.Errorf("active credential: %w", err)
	}
	defer live.Zero()

	accounts, err := st.ListAccounts(ctx)
	if err != nil {
		return store.Account{}, false, false, fmt.Errorf("list accounts: %w", err)
	}

	// 1. Byte-match — authoritative when it hits.
	if len(live.Bytes) > 0 {
		for i := range accounts {
			stash, err := claude.RetrieveStash(ctx, accounts[i].KeyringRef)
			if err != nil {
				continue
			}
			match := bytes.Equal(stash.Bytes, live.Bytes)
			stash.Zero()
			if match {
				return accounts[i], true, false, nil
			}
		}
	}

	// 2. Identity fallback — survives a token rotation that desynced the
	// live blob from every stash.
	if cc != nil {
		oa, err := cc.ReadOAuthAccount(ctx)
		if err == nil && oa != nil && oa.EmailAddress != "" {
			acct, gErr := st.GetAccountByIdentity(ctx, oa.EmailAddress, oa.OrganizationUUID)
			switch {
			case gErr == nil:
				return acct, true, false, nil
			case errors.Is(gErr, store.ErrAccountNotFound):
				// neither method resolved — fall through
			default:
				return store.Account{}, false, false, gErr
			}
		}
	}

	return store.Account{}, false, len(live.Bytes) == 0, nil
}

// UnknownActiveEmail returns the Claude email currently in the live slot
// when it belongs to NO account aimonitor manages — another app, or a
// `claude /login`, signed into an account that hasn't been imported.
//
// Returns "" when: the active account is known (ResolveActiveAccount
// found it), the live slot is empty (nothing signed in → nothing to
// import), or no identity can be read from ~/.claude.json (we can't name
// the account to offer importing it). The email-present requirement is
// itself the guard against nagging on a bare fresh install.
func UnknownActiveEmail(ctx context.Context, st *store.Store, p provider.Provider, cc *claudeconfig.Store) string {
	if _, found, err := ResolveActiveAccount(ctx, st, p, cc); err != nil || found {
		return "" // known account, or couldn't resolve — not an import prompt
	}
	live, err := p.ActiveCredential(ctx)
	if err != nil {
		return ""
	}
	defer live.Zero()
	if len(live.Bytes) == 0 {
		return "" // nothing signed in
	}
	if cc == nil {
		return ""
	}
	oa, err := cc.ReadOAuthAccount(ctx)
	if err != nil || oa == nil || oa.EmailAddress == "" {
		return "" // can't name the account → can't offer a meaningful import
	}
	return oa.EmailAddress
}

// resolveUnknownActiveEmail is the StatusPublisher's UnknownActiveEmail
// resolver, with the claudeconfig handle built once and captured.
func resolveUnknownActiveEmail(s *Server) func(ctx context.Context) string {
	cc, _ := claudeconfig.New()
	return func(ctx context.Context) string {
		return UnknownActiveEmail(ctx, s.store, s.provider, cc)
	}
}
