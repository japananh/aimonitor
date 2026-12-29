package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/japananh/aimonitor/internal/provider"
	"github.com/japananh/aimonitor/internal/provider/claude"
	"github.com/japananh/aimonitor/internal/store"
	"github.com/japananh/aimonitor/internal/util/filelock"
)

// Trigger names recorded in the per-attempt usage log line.
const (
	TriggerTimer    = "timer"    // scheduler's regular tick
	TriggerKick     = "kick"     // scheduler tick after an active-account change
	TriggerAutoSwap = "autoswap" // candidate refresh at swap-decision time
	TriggerPopover  = "popover"  // `usage refresh --inactive`, run on popover open
	TriggerCLI      = "cli"      // `usage refresh [label]`: the Refresh buttons or a terminal
)

type triggerKey struct{}

// WithUsageTrigger tags ctx with the path that starts a usage fetch, for the
// log line. Untagged callers log as "unknown".
func WithUsageTrigger(ctx context.Context, trigger string) context.Context {
	return context.WithValue(ctx, triggerKey{}, trigger)
}

func usageTrigger(ctx context.Context) string {
	if t, ok := ctx.Value(triggerKey{}).(string); ok && t != "" {
		return t
	}
	return "unknown"
}

// usageFlightWait bounds the wait behind another fetch of the same account:
// longer than a usage HTTP call (10 s) plus a token refresh. A var for tests.
var usageFlightWait = 45 * time.Second

const usageFlightPoll = 50 * time.Millisecond

// usageClock is the clock the fetch gate reads; tests replace it.
var usageClock = time.Now

var errUsageLockTimeout = errors.New("usage fetch still in progress elsewhere")

// errNoLiveCredential marks a flight that found nothing to fetch with.
var errNoLiveCredential = errors.New("no live credential")

// usageLockPath is the per-account advisory lock shared by the daemon and every
// CLI process. AIMONITOR_USAGE_LOCK_DIR relocates it (tests).
func usageLockPath(accountID int64) string {
	dir := os.Getenv("AIMONITOR_USAGE_LOCK_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = os.TempDir()
		}
		dir = home
	}
	return filepath.Join(dir, fmt.Sprintf(".aimonitor-usage-%d.lock", accountID))
}

// acquireUsageLock waits for acct's usage lock until ctx ends or
// usageFlightWait passes.
func acquireUsageLock(ctx context.Context, accountID int64) (*filelock.FileLock, error) {
	path := usageLockPath(accountID)
	deadline := time.Now().Add(usageFlightWait)
	for {
		l, err := filelock.TryAcquire(path)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, filelock.ErrLocked) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("account %d: %w", accountID, errUsageLockTimeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(usageFlightPoll):
		}
	}
}

// withUsageFlight runs fn, the whole credential-read + HTTP + persist
// sequence, as the only fetch for acct across all processes. The gate is
// re-checked under the lock, so a caller that waited behind another fetch
// finds the fresh snapshot (or the 429 cooldown) it left and returns
// *RefreshSkippedError instead of calling Anthropic again. Logs one line per
// attempt, skipped or not.
//
// Callers must not hold the switch lock: it is taken after this one.
func withUsageFlight(ctx context.Context, st *store.Store, acct store.Account, minAge time.Duration, fn func() (provider.Limits, error)) (provider.Limits, error) {
	trigger := usageTrigger(ctx)
	lock, err := acquireUsageLock(ctx, acct.ID)
	switch {
	case err == nil:
		defer func() { _ = lock.Release() }()
	case errors.Is(err, errUsageLockTimeout) || ctx.Err() != nil:
		logUsageAttempt(acct.ID, trigger, "error", err)
		return provider.Limits{}, err
	default:
		// An unusable lock file must not stop usage fetching; only a held lock waits.
		logger.Warn("usage lock unavailable; fetching unserialized", "account_id", acct.ID, "err", err)
	}

	if skip := fetchGate(ctx, st, acct, usageClock(), minAge); skip != nil {
		logUsageAttempt(acct.ID, trigger, skipOutcome(skip), skip)
		return provider.Limits{}, skip
	}
	lim, err := fn()
	switch {
	case err == nil:
		logUsageAttempt(acct.ID, trigger, "ok", nil)
	case errors.Is(err, errNoLiveCredential):
		logUsageAttempt(acct.ID, trigger, "skip-no-credential", nil)
	case claude.IsThrottledError(err):
		logUsageAttempt(acct.ID, trigger, "429", err)
	default:
		logUsageAttempt(acct.ID, trigger, "error", err)
	}
	return lim, err
}

func skipOutcome(skip *RefreshSkippedError) string {
	if skip.Reason == SkipFresh {
		return "skip-fresh"
	}
	return "skip-gate"
}

// logUsageAttempt writes the per-attempt line. Account ids only, never labels
// or emails; err is logged for errors and 429s (it carries Retry-After).
func logUsageAttempt(accountID int64, trigger, outcome string, err error) {
	args := []any{"account_id", accountID, "trigger", trigger, "outcome", outcome}
	var skip *RefreshSkippedError
	switch {
	case errors.As(err, &skip):
		args = append(args, "reason", string(skip.Reason), "until", skip.Until.Local().Format(time.RFC3339))
	case claude.IsThrottledError(err):
		args = append(args, "retry_after", retryAfterLog(err))
	case err != nil:
		args = append(args, "err", err)
	}
	logger.Info("usage fetch", args...)
}
