package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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

const usageLockPrefix, usageLockSuffix = "usage-", ".lock"

// usageLockPath is the per-account advisory lock shared by the daemon and
// every CLI process. It sits beside the database, so the processes that share
// the data also share the lock, and uninstall finds it with the rest of the
// app's files. ok is false for an in-memory store: it is private to this
// process, so there is nothing to serialize against.
func usageLockPath(st *store.Store, accountID int64) (path string, ok bool) {
	if st == nil || st.Path == "" || st.Path == ":memory:" {
		return "", false
	}
	return filepath.Join(filepath.Dir(st.Path), fmt.Sprintf("%s%d%s", usageLockPrefix, accountID, usageLockSuffix)), true
}

// UsageLockPaths lists the usage lock files beside the database at dbPath,
// for uninstall.
func UsageLockPaths(dbPath string) []string {
	paths, _ := filepath.Glob(filepath.Join(filepath.Dir(dbPath), usageLockPrefix+"*"+usageLockSuffix))
	return paths
}

// RemoveUsageLock deletes acct's usage lock file, for `aimonitor remove`. A
// missing file (never fetched, or an in-memory store) is not an error.
func RemoveUsageLock(st *store.Store, accountID int64) error {
	path, ok := usageLockPath(st, accountID)
	if !ok {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// acquireUsageLock waits for acct's usage lock until ctx ends or
// usageFlightWait passes.
func acquireUsageLock(ctx context.Context, path string, accountID int64) (*filelock.FileLock, error) {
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
	var lock *filelock.FileLock
	var err error
	if path, ok := usageLockPath(st, acct.ID); ok {
		lock, err = acquireUsageLock(ctx, path, acct.ID)
	}
	switch {
	case err == nil:
		defer func() { _ = lock.Release() }() // nil-safe: no lock for an in-memory store
	case errors.Is(err, errUsageLockTimeout) || ctx.Err() != nil:
		logUsageAttempt(acct, trigger, "error", err)
		return provider.Limits{}, err
	default:
		// An unusable lock file must not stop usage fetching; only a held lock waits.
		logger.Warn("usage lock unavailable; fetching unserialized", "account_id", acct.ID, "err", err)
	}

	if skip := fetchGate(ctx, st, acct, usageClock(), minAge); skip != nil {
		logUsageAttempt(acct, trigger, skipOutcome(skip), skip)
		return provider.Limits{}, skip
	}
	lim, err := fn()
	switch {
	case err == nil:
		logUsageAttempt(acct, trigger, "ok", nil)
	case errors.Is(err, errNoLiveCredential):
		logUsageAttempt(acct, trigger, "skip-no-credential", nil)
	case claude.IsThrottledError(err):
		logUsageAttempt(acct, trigger, "429", err)
	default:
		logUsageAttempt(acct, trigger, "error", err)
	}
	return lim, err
}

func skipOutcome(skip *RefreshSkippedError) string {
	if skip.Reason == SkipFresh {
		return "skip-fresh"
	}
	return "skip-gate"
}

var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)

// redactIdentity masks email-shaped tokens and the account label in the form
// the error sites embed it (%q). A bare-substring replace would mangle
// unrelated text ("status 502" for label "2") and leak the rest of an email
// that contains the label, so emails go first and only the quoted label goes.
func redactIdentity(acct store.Account, msg string) string {
	msg = emailRe.ReplaceAllString(msg, "<email>")
	if acct.Label != "" {
		msg = strings.ReplaceAll(msg, strconv.Quote(acct.Label), `"<account>"`)
	}
	return msg
}

// logUsageAttempt writes the per-attempt line. Account ids only, never labels
// or emails (redacted out of err); err is logged for errors and 429s (it
// carries Retry-After).
func logUsageAttempt(acct store.Account, trigger, outcome string, err error) {
	args := []any{"account_id", acct.ID, "trigger", trigger, "outcome", outcome}
	var skip *RefreshSkippedError
	switch {
	case errors.As(err, &skip):
		args = append(args, "reason", string(skip.Reason), "until", skip.Until.Local().Format(time.RFC3339))
	case claude.IsThrottledError(err):
		args = append(args, "retry_after", retryAfterLog(err))
	case err != nil:
		args = append(args, "err", redactIdentity(acct, err.Error()))
	}
	logger.Info("usage fetch", args...)
}
