package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/japananh/aimonitor/internal/provider"
)

func TestLimits_RoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	acct, err := s.CreateAccount(ctx, Account{Label: "l", KeyringRef: "ref"})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	if _, err := s.GetLimits(ctx, acct.ID); !errors.Is(err, ErrLimitsNotFound) {
		t.Fatalf("want ErrLimitsNotFound, got %v", err)
	}

	want := provider.Limits{
		FiveHourPct:     73.5,
		FiveHourResetAt: time.Now().Add(2 * time.Hour).Truncate(time.Millisecond),
		SevenDayPct:     41.0,
		SevenDayResetAt: time.Now().Add(5 * 24 * time.Hour).Truncate(time.Millisecond),
		Source:          "oauth",
		FetchedAt:       time.Now().Truncate(time.Millisecond),
	}
	if err := s.PutLimits(ctx, acct.ID, want); err != nil {
		t.Fatalf("PutLimits: %v", err)
	}

	got, err := s.GetLimits(ctx, acct.ID)
	if err != nil {
		t.Fatalf("GetLimits: %v", err)
	}
	if got.FiveHourPct != want.FiveHourPct || got.SevenDayPct != want.SevenDayPct {
		t.Errorf("percentages: got %+v want %+v", got, want)
	}
	if !got.FiveHourResetAt.Equal(want.FiveHourResetAt) {
		t.Errorf("FiveHourResetAt: got %v want %v", got.FiveHourResetAt, want.FiveHourResetAt)
	}
	if got.Source != "oauth" {
		t.Errorf("Source = %q want oauth", got.Source)
	}
}

func TestLimits_NullableResets(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	acct, _ := s.CreateAccount(ctx, Account{Label: "l", KeyringRef: "ref"})

	// Anthropic may omit reset times for windows the account hasn't used.
	// Storing/reading zero times should round-trip cleanly via the
	// nullable INTEGER columns.
	if err := s.PutLimits(ctx, acct.ID, provider.Limits{FiveHourPct: 5.0}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := s.GetLimits(ctx, acct.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.FiveHourResetAt.IsZero() {
		t.Errorf("FiveHourResetAt should be zero when omitted, got %v", got.FiveHourResetAt)
	}
	if !got.SevenDayResetAt.IsZero() {
		t.Errorf("SevenDayResetAt should be zero when omitted, got %v", got.SevenDayResetAt)
	}
}

func TestLimits_Upsert(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	acct, _ := s.CreateAccount(ctx, Account{Label: "l", KeyringRef: "ref"})

	_ = s.PutLimits(ctx, acct.ID, provider.Limits{FiveHourPct: 10})
	_ = s.PutLimits(ctx, acct.ID, provider.Limits{FiveHourPct: 90})

	got, _ := s.GetLimits(ctx, acct.ID)
	if got.FiveHourPct != 90 {
		t.Errorf("upsert should overwrite; got %v want 90", got.FiveHourPct)
	}
}

func TestLimits_AbsentWindowRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	acct, _ := s.CreateAccount(ctx, Account{Label: "bo", KeyringRef: "ref-bo"})

	if err := s.PutLimits(ctx, acct.ID, provider.Limits{
		SevenDayPct: 55, SevenDayResetAt: time.Now().Add(24 * time.Hour), NoFiveHour: true,
	}); err != nil {
		t.Fatalf("PutLimits: %v", err)
	}
	got, err := s.GetLimits(ctx, acct.ID)
	if err != nil {
		t.Fatalf("GetLimits: %v", err)
	}
	if !got.NoFiveHour || got.NoSevenDay || got.SevenDayPct != 55 || !got.FiveHourResetAt.IsZero() {
		t.Errorf("round-trip wrong: %+v", got)
	}
	var pct, reset any
	if err := s.DB.QueryRowContext(ctx,
		`SELECT five_hour_pct, five_hour_reset_at FROM oauth_usage WHERE account_id = ?`, acct.ID).Scan(&pct, &reset); err != nil {
		t.Fatal(err)
	}
	if pct != nil || reset != nil {
		t.Errorf("want NULL pct+reset in the table, got %v / %v", pct, reset)
	}

	hist, err := s.ListUsageHistory(ctx, acct.ID, time.Now().Add(-time.Hour))
	if err != nil || len(hist) != 1 || !hist[0].NoFiveHour || hist[0].NoSevenDay {
		t.Errorf("history should carry the NULL 5h: %+v err=%v", hist, err)
	}

	// A genuine 0% stays distinct from absent.
	_ = s.PutLimits(ctx, acct.ID, provider.Limits{FiveHourPct: 0, SevenDayPct: 55})
	got, _ = s.GetLimits(ctx, acct.ID)
	if got.NoFiveHour {
		t.Errorf("real 0%% must not read as absent")
	}
}
