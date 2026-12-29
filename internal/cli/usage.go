package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/japananh/aimonitor/internal/claudeconfig"
	"github.com/japananh/aimonitor/internal/daemon"
	"github.com/japananh/aimonitor/internal/provider"
	"github.com/japananh/aimonitor/internal/provider/claude"
	"github.com/japananh/aimonitor/internal/store"
)

func newUsageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Inspect or refresh per-account usage",
	}
	cmd.AddCommand(newUsageRefreshCmd())
	return cmd
}

func newUsageRefreshCmd() *cobra.Command {
	var inactiveOnly bool
	cmd := &cobra.Command{
		Use:   "refresh [label]",
		Short: "Fetch current 5h/7d usage (all accounts, only inactive, or one by label)",
		Long: `Fetch and store current usage, refreshing an account's stashed token if
it has expired.

With no argument, refreshes EVERY account, including the active one
(best-effort — per-account failures are reported but don't fail the run).
The active account is refreshed through the Switcher's locked live path so
its stash stays in sync with the live keychain slot.

With --inactive, refreshes every account EXCEPT the active one. The daemon
keeps the active account fresh on its own cadence; this is what the popover
calls on open so inactive accounts aren't polled continuously in the
background.

With a <label>, refreshes just that account and FAILS (non-zero exit) if
the fetch can't complete, so the caller sees the error.

An account is NOT re-fetched while it is rate-limited after a 429, at a
usage limit that has not reset yet, or fetched under 5 minutes ago; its
last stored numbers are shown instead. Only the rate-limited case fails a
single-label refresh.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Log fetch attempts to the daemon's log file so manual and popover
			// refreshes show up beside the scheduler's.
			if w := cliLogWriter(); w != nil {
				daemon.SetLogWriter(w)
				defer daemon.SetLogWriter(nil)
			}
			return withRuntime(cmd.Context(), func(ctx context.Context, s *store.Store, p provider.Provider) error {
				if len(args) == 1 {
					return runUsageRefreshOne(ctx, cmd, s, p, args[0])
				}
				return runUsageRefresh(ctx, cmd, s, p, inactiveOnly)
			})
		},
	}
	cmd.Flags().BoolVar(&inactiveOnly, "inactive", false, "refresh only inactive accounts (skip the active one)")
	return cmd
}

// runUsageRefreshOne refreshes a single account by label and returns the
// error (non-zero exit) on failure so the widget can show it per-row.
func runUsageRefreshOne(ctx context.Context, cmd *cobra.Command, s *store.Store, p provider.Provider, label string) error {
	acct, err := s.GetAccountByLabel(ctx, label)
	if err != nil {
		if errors.Is(err, store.ErrAccountNotFound) {
			return fmt.Errorf("no account labeled %q (see `aimonitor list`)", label)
		}
		return err
	}

	ctx = daemon.WithUsageTrigger(ctx, daemon.TriggerCLI)
	cc, _ := claudeconfig.New()
	active, found, _ := daemon.ResolveActiveAccount(ctx, s, p, cc)
	isActive := found && active.ID == acct.ID

	fetcher := claude.NewUsageFetcher()
	var lim provider.Limits
	if isActive {
		// The active account's stash must stay in sync with the live slot,
		// so route through the Switcher's locked live-refresh path rather
		// than the stash-rotating RefreshAccountUsage.
		lim, err = daemon.RefreshActiveUsage(ctx, s, daemon.NewSwitcher(s, p), fetcher, acct)
	} else {
		lim, err = daemon.RefreshAccountUsage(ctx, s, fetcher, claude.NewTokenRefresher(), acct)
	}
	var skip *daemon.RefreshSkippedError
	if errors.As(err, &skip) && skip.Reason != daemon.SkipRateLimited {
		printHeld(cmd, label, skip)
		return nil
	}
	if err != nil {
		return fmt.Errorf("refresh %q: %w", label, err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s 5h %s  7d %s\n", label, lim.FiveHourText(), lim.SevenDayText())
	return nil
}

// printHeld reports an account the fetch gate held back, with its cached
// numbers when there are any.
func printHeld(cmd *cobra.Command, label string, skip *daemon.RefreshSkippedError) {
	if skip.HasCached {
		fmt.Fprintf(cmd.OutOrStdout(), "%-18s 5h %s  7d %s  (cached: %v)\n", label, skip.Cached.FiveHourText(), skip.Cached.SevenDayText(), skip)
		return
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%-18s held: %v\n", label, skip)
}

func runUsageRefresh(ctx context.Context, cmd *cobra.Command, s *store.Store, p provider.Provider, inactiveOnly bool) error {
	accounts, err := s.ListAccounts(ctx)
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No accounts to refresh.")
		return nil
	}

	trigger := daemon.TriggerCLI
	if inactiveOnly {
		trigger = daemon.TriggerPopover // the app's popover-open refresh
	}
	ctx = daemon.WithUsageTrigger(ctx, trigger)

	// Identify the active account so it can be refreshed through the safe
	// live-refresh path (which keeps its stash in sync with the live slot)
	// rather than the stash-rotating RefreshAccountUsage.
	cc, _ := claudeconfig.New()
	activeID := int64(-1)
	if active, found, rErr := daemon.ResolveActiveAccount(ctx, s, p, cc); rErr == nil && found {
		activeID = active.ID
	}

	fetcher := claude.NewUsageFetcher()
	refresher := claude.NewTokenRefresher()
	sw := daemon.NewSwitcher(s, p)

	var refreshed, skipped, held, failed int
	for _, acct := range accounts {
		if acct.ID == activeID && inactiveOnly {
			skipped++
			continue
		}
		var lim provider.Limits
		var err error
		if acct.ID == activeID {
			lim, err = daemon.RefreshActiveUsage(ctx, s, sw, fetcher, acct)
		} else {
			lim, err = daemon.RefreshAccountUsage(ctx, s, fetcher, refresher, acct)
		}
		var skip *daemon.RefreshSkippedError
		if errors.As(err, &skip) {
			printHeld(cmd, acct.Label, skip)
			held++
			continue
		}
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "%-18s failed: %v\n", acct.Label, err)
			failed++
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%-18s 5h %s  7d %s\n", acct.Label, lim.FiveHourText(), lim.SevenDayText())
		refreshed++
	}
	if skipped > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "\n%d refreshed, %d skipped (active), %d failed.\n", refreshed, skipped, failed)
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "\n%d refreshed, %d failed.\n", refreshed, failed)
	}
	if held > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "%d not re-fetched (rate-limited, at limit, or fetched <5m ago).\n", held)
	}
	return nil
}
