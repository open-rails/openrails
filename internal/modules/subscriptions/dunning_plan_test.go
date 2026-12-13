package subscriptions

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func strPtr(s string) *string        { return &s }
func boolPtr(b bool) *bool           { return &b }
func i32Ptr(v int32) *int32          { return &v }
func i64Ptr(v int64) *int64          { return &v }
func timePtr(t time.Time) *time.Time { return &t }

func TestBuildDunningSummary_ThreeWaySplitAndAging(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	farNextBill := now.Add(10 * 24 * time.Hour)
	nearNextBill := now.Add(48 * time.Hour) // inside NMI's 72h cutoff

	makeRow := func(policy, dunningState, action string, waitingMethod, resumedUnattempted bool, overdueAt time.Time, periodEnd *time.Time, cur *string, mrr int64) gen.ListRecoverableDunningRow {
		row := gen.ListRecoverableDunningRow{
			ID:                 uuid.New(),
			CollectionPolicy:   policy,
			UpdatedAt:          now,
			OverdueSince:       timePtr(overdueAt),
			WaitingMethod:      boolPtr(waitingMethod),
			ResumedUnattempted: boolPtr(resumedUnattempted),
			PeriodEndsAt:       periodEnd,
			CadenceMonths:      i32Ptr(1),
			Currency:           cur,
			MonthlyMrr:         i64Ptr(mrr),
		}
		if dunningState != "" {
			row.DunningState = strPtr(dunningState)
		}
		if action != "" {
			row.LastDeclineAction = strPtr(action)
		}
		return row
	}

	recoverableRows := []gen.ListRecoverableDunningRow{
		// 3 auto-retrying USD (0-3d, $10 each = $30)
		makeRow("nmi_schedule", "retrying", "retry", false, false, now.Add(-24*time.Hour), &farNextBill, strPtr("USD"), 10_000_000),
		makeRow("nmi_schedule", "retrying", "retry", false, false, now.Add(-24*time.Hour), &farNextBill, strPtr("USD"), 10_000_000),
		makeRow("nmi_schedule", "retrying", "retry", false, false, now.Add(-24*time.Hour), &farNextBill, strPtr("USD"), 10_000_000),
		// 2 resumed backlog USD (15d+, $25 each = $50)
		makeRow("nmi_schedule", "resumed_backlog", "retry", false, true, now.Add(-20*24*time.Hour), &farNextBill, strPtr("USD"), 25_000_000),
		makeRow("nmi_schedule", "resumed_backlog", "retry", false, true, now.Add(-20*24*time.Hour), &farNextBill, strPtr("USD"), 25_000_000),
		// 2 waiting on new card USD (4-7d, $12.50 each = $25)
		makeRow("nmi_schedule", "awaiting_method", "fix_payment_method", true, false, now.Add(-5*24*time.Hour), &farNextBill, strPtr("USD"), 12_500_000),
		makeRow("nmi_schedule", "retrying", "fix_payment_method", false, false, now.Add(-6*24*time.Hour), &farNextBill, strPtr("USD"), 12_500_000),
		// 1 waiting on new card EUR (8-14d, €15)
		makeRow("engine", "awaiting_method", "fix_payment_method", true, false, now.Add(-10*24*time.Hour), &farNextBill, strPtr("EUR"), 15_000_000),
		// Unpriced past_due sub still increments count without adding a currency entry.
		makeRow("engine", "retrying", "retry", false, false, now.Add(-24*time.Hour), &farNextBill, nil, 0),
		// NMI schedule within 72h cutoff ("Skipped near next billing"): stays in
		// Recoverable + Aging, but excluded from AutoRetrying and ResumedBacklog.
		makeRow("nmi_schedule", "resumed_backlog", "retry", false, true, now.Add(-12*24*time.Hour), &nearNextBill, strPtr("USD"), 20_000_000),
	}

	// Rolled-forward NMI resumed_backlog unpaid for 5 months: open invoice due_at
	// is 10d ago, but last settled payment was 5 months ago -> must age as 15d+.
	rolledBacklog := makeRow("nmi_schedule", "resumed_backlog", "retry", false, true, now.Add(-10*24*time.Hour), &farNextBill, strPtr("USD"), 15_000_000)
	rolledBacklog.LastPaidAt = timePtr(now.AddDate(0, -5, 0))
	recoverableRows = append(recoverableRows, rolledBacklog)

	nonRecoverableRows := []gen.SummarizeNonRecoverableChurn30dRow{
		{
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(4),
			MonthlyMrr:        i64Ptr(40_000_000), // $40.00
		},
	}

	summary, err := buildDunningSummary(recoverableRows, nonRecoverableRows, now)
	require.NoError(t, err)

	// Recoverable total includes all 11 live past_due rows (excludes non-recoverable 30d churn).
	require.Equal(t, 11, summary.Recoverable.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("15"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("140"), Currency: catalog.Currency("USD")},
	}, summary.Recoverable.MRR)

	// Auto-retrying excludes the 3 waiting-on-new-card rows AND the 1 NMI 72h cutoff row.
	require.Equal(t, 7, summary.AutoRetrying.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("95"), Currency: catalog.Currency("USD")},
	}, summary.AutoRetrying.MRR)

	// Resumed backlog excludes the NMI 72h cutoff row (2 + 1 rolled = 3).
	require.Equal(t, 3, summary.ResumedBacklog.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("65"), Currency: catalog.Currency("USD")},
	}, summary.ResumedBacklog.MRR)

	// Waiting on new card (fix_payment_method).
	require.Equal(t, 3, summary.WaitingOnNewCard.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("15"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("25"), Currency: catalog.Currency("USD")},
	}, summary.WaitingOnNewCard.MRR)

	// Non-recoverable involuntary churn reported separately.
	require.Equal(t, 4, summary.NonRecoverable30d.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("40"), Currency: catalog.Currency("USD")},
	}, summary.NonRecoverable30d.MRR)

	// Aging buckets always appear in canonical order; rolledBacklog lands in 15d+, not 8-14d.
	require.Len(t, summary.Aging, 4)
	require.Equal(t, billing.DunningAge0To3Days, summary.Aging[0].Bucket)
	require.Equal(t, 4, summary.Aging[0].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("30"), Currency: catalog.Currency("USD")}}, summary.Aging[0].MRR)

	require.Equal(t, billing.DunningAge4To7Days, summary.Aging[1].Bucket)
	require.Equal(t, 2, summary.Aging[1].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("25"), Currency: catalog.Currency("USD")}}, summary.Aging[1].MRR)

	require.Equal(t, billing.DunningAge8To14Days, summary.Aging[2].Bucket)
	require.Equal(t, 2, summary.Aging[2].Count) // EUR waiting + USD cutoff row
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("15"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("20"), Currency: catalog.Currency("USD")},
	}, summary.Aging[2].MRR)

	require.Equal(t, billing.DunningAge15Plus, summary.Aging[3].Bucket)
	require.Equal(t, 3, summary.Aging[3].Count) // 2 resumed + 1 rolledBacklog
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("65"), Currency: catalog.Currency("USD")}}, summary.Aging[3].MRR)
}

func TestBuildDunningSummary_EmptyReturnsNonNilSlices(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	summary, err := buildDunningSummary(nil, nil, now)
	require.NoError(t, err)
	require.Equal(t, 0, summary.Recoverable.Count)
	require.NotNil(t, summary.Recoverable.MRR)
	require.NotNil(t, summary.AutoRetrying.MRR)
	require.NotNil(t, summary.ResumedBacklog.MRR)
	require.NotNil(t, summary.WaitingOnNewCard.MRR)
	require.NotNil(t, summary.NonRecoverable30d.MRR)
	require.Len(t, summary.Aging, 4)
	for _, b := range summary.Aging {
		require.Equal(t, 0, b.Count)
		require.NotNil(t, b.MRR)
	}
}

func TestBuildDunningPlanCases_BudgetAndCutoff(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	recent := now.AddDate(0, -1, 0)
	stale := now.AddDate(0, -7, 0)
	farNextBill := now.Add(10 * 24 * time.Hour)
	nearNextBill := now.Add(48 * time.Hour) // within NMI 72h cutoff

	cutoffID := uuid.New()
	resumed := []gen.ListResumedAutoRetryBacklogRow{
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "past_due", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: &recent, PeriodEndsAt: &farNextBill},
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "past_due", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: &recent, PeriodEndsAt: &farNextBill},
		{ID: cutoffID, CustomerID: uuid.New(), Status: "past_due", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: &recent, PeriodEndsAt: &nearNextBill},
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "past_due", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: &recent, PeriodEndsAt: &farNextBill},
	}
	unread := []gen.BillingSubscription{
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "active", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: &recent},
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "active", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: &stale},
		// Annual subscription paid 12m+10d ago whose unpaid due date (CurrentPeriodEndsAt) is only 10d ago must NOT be marked EndsUnpaid.
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "active", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: timePtr(now.AddDate(-1, 0, -10)), CurrentPeriodEndsAt: timePtr(now.AddDate(0, 0, -10))},
	}

	cases, truncated := buildDunningPlanCases(resumed, unread, 2, now)
	require.False(t, truncated)
	require.Len(t, cases, 6, "cutoff resumed case must be excluded from collection schedule")
	for _, c := range cases {
		require.NotEqual(t, billing.SubscriptionID(cutoffID), c.SubscriptionID)
	}
	require.Equal(t, 0, *cases[0].Day)
	require.Equal(t, 0, *cases[1].Day)
	require.Equal(t, 1, *cases[2].Day)
	require.False(t, cases[2].AwaitingRead)
	require.Equal(t, 1, *cases[3].Day)
	require.True(t, cases[3].AwaitingRead)
	require.False(t, cases[3].EndsUnpaid)
	require.Nil(t, cases[4].Day)
	require.True(t, cases[4].AwaitingRead)
	require.True(t, cases[4].EndsUnpaid)
	require.NotNil(t, cases[5].Day)
	require.True(t, cases[5].AwaitingRead)
	require.False(t, cases[5].EndsUnpaid, "annual plan 10d past PeriodEnd must not be predicted EndsUnpaid")
}

type stubDunningMerchantConfig struct{}

func (s *stubDunningMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Test Shop", billing.MerchantSettings{}, nil
}
func (s *stubDunningMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (s *stubDunningMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (s *stubDunningMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (s *stubDunningMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (s *stubDunningMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

func TestResumedBacklogPlan_AgingAndWaitingOnNewCardConsistency(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "dunning_plan_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(&stubDunningMerchantConfig{})

	mid := billing.MerchantID(uuid.New())
	mctx := merchant.WithID(ctx, mid)
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "dp-"+uuid.NewString()[:8])
	require.NoError(t, err)

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'acct_1')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived)
			VALUES ($1, $2, 'prod-1', 'Prod 1', 'core', 1, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			VALUES ($1, $2, $3, 'p-1', 'prod-1:p-1', 'fixed', 20000000, 'USD', 1, false, 1, 0)`,
			mid.UUID(), priceID, prodID)
		return err
	})
	require.NoError(t, err)

	invNum := int64(0)
	seedResumed := func(dueAt time.Time, dunningState, dunningWait, declineAction string) uuid.UUID {
		t.Helper()
		invNum++
		custID := uuid.New()
		subID := uuid.New()
		invID := uuid.New()
		periodStart := dueAt.AddDate(0, -1, 0)
		nextPeriodEnd := dueAt.AddDate(0, 1, 0)
		var waitPtr *string
		var endsPtr *time.Time
		if dunningWait != "" {
			waitPtr = &dunningWait
			e := now.AddDate(0, 0, 14)
			endsPtr = &e
		}
		err := database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, dunning_state, rail, collection_policy, card_subscription,
				current_period_starts_at, current_period_ends_at, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'past_due', $7, 'nmi', 'nmi_schedule', true, $8, $9, $8, $10, $10)`,
				mid.UUID(), subID, custID, pspID, prodID, priceID, dunningState, periodStart, dueAt, now); err != nil {
				return err
			}
			// Invoice created_at is `now` (simulating a recent import) while due_at / period_starts_at is the actual overdue date.
			if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
				merchant_id, id, customer_id, subscription_id, number, origin, subscription_bill_kind, collection_owner,
				status, payment_status, collection_method, currency, subtotal, total,
				period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines, dunning_wait, dunning_ends_at, dunning_resumed_at, finalized_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 'subscription', 'renewal', 'nmi_schedule',
				'open', 'requires_payment_method', 'charge_automatically', 'USD', 20000000, 20000000,
				$6, $7, $6, 0, 0, $8, $9, $10, $10, $10, $10)`,
				mid.UUID(), invID, custID, subID, invNum, dueAt, nextPeriodEnd, waitPtr, endsPtr, now); err != nil {
				return err
			}
			if declineAction != "" {
				if _, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
					merchant_id, id, customer_id, subscription_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
					amount, currency, attempted_at, renewal_due_at, step, outcome, decline_cause, reason, action
				) VALUES ($1, $2, $3, $4, $5, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
					20000000, 'USD', $6, $7, '', 'declined', 'issuer', 'do_not_honor', $8)`,
					mid.UUID(), uuid.New(), custID, subID, pspID, dueAt.Add(time.Hour), dueAt, declineAction); err != nil {
					return err
				}
			}
			return nil
		})
		require.NoError(t, err)
		return subID
	}

	sub0to3 := seedResumed(now.Add(-24*time.Hour), "resumed_backlog", "", "retry")
	subFutureDue := seedResumed(now.Add(6*time.Hour), "resumed_backlog", "", "retry")
	sub4to7 := seedResumed(now.Add(-5*24*time.Hour), "resumed_backlog", "", "retry")
	sub8to14 := seedResumed(now.Add(-10*24*time.Hour), "resumed_backlog", "", "retry")
	sub15Plus := seedResumed(now.Add(-20*24*time.Hour), "resumed_backlog", "", "retry")
	// Resumed backlog subscription with NO decline attempt yet (last_decline.action IS NULL).
	subNoDecline := seedResumed(now.Add(-3*24*time.Hour), "resumed_backlog", "", "")
	subFixCard := seedResumed(now.Add(-18*24*time.Hour), "resumed_backlog", "", "fix_payment_method")
	subWaitCard := seedResumed(now.Add(-6*24*time.Hour), "resumed_backlog", "payment_method", "retry")
	subNonRec := seedResumed(now.Add(-9*24*time.Hour), "resumed_backlog", "", "non_recoverable")
	// NMI resumed backlog within 72h of next scheduled billing (dueAt = now - 29d, periodEnd = now + 1d).
	subNearCutoff := seedResumed(now.Add(-29*24*time.Hour), "resumed_backlog", "", "retry")

	// Non-recoverable 30d churn edge cases:
	// 1. Recurring sub ended 10 days ago with non_recoverable rebill decline -> MUST count.
	// 2. Old dead NMI schedule ended 90 days ago whose schedule declined 5 days ago -> MUST NOT count.
	// 3. Never-paid initial signup decline 5 days ago -> MUST NOT count.
	seedEndedNonRec := func(startedAt, endedAt *time.Time, attemptKind string, attemptedAt time.Time) {
		t.Helper()
		custID, subID := uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription,
				started_at, ended_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'ended', 'dunning_exhausted', 'nmi', 'nmi_schedule', true, $7, $8, $9, $9)`,
				mid.UUID(), subID, custID, pspID, prodID, priceID, startedAt, endedAt, now); err != nil {
				return err
			}
			var renewalDueAt *time.Time
			if attemptKind == "rebill" {
				t := attemptedAt.Add(-time.Hour)
				renewalDueAt = &t
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
				merchant_id, id, customer_id, subscription_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
				amount, currency, attempted_at, renewal_due_at, step, outcome, decline_cause, reason, action
			) VALUES ($1, $2, $3, $4, $5, 'nmi', $6, 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
				20000000, 'USD', $7, $8, '', 'declined', 'fraud', 'stolen_card', 'non_recoverable')`,
				mid.UUID(), uuid.New(), custID, subID, pspID, attemptKind, attemptedAt, renewalDueAt)
			return err
		}))
	}
	seedEndedNonRec(timePtr(now.AddDate(0, -3, 0)), timePtr(now.Add(-10*24*time.Hour)), "rebill", now.Add(-10*24*time.Hour))
	seedEndedNonRec(timePtr(now.AddDate(-1, 0, 0)), timePtr(now.Add(-90*24*time.Hour)), "rebill", now.Add(-5*24*time.Hour))
	seedEndedNonRec(nil, timePtr(now.Add(-5*24*time.Hour)), "initial", now.Add(-5*24*time.Hour))

	plan, err := ResumedBacklogPlan(mctx, database, mid.UUID(), now)
	require.NoError(t, err)

	// Summary counts:
	// - Recoverable: 6 eligible resumed + 1 near-cutoff resumed + 2 waiting on new card = 9 (non_recoverable excluded).
	// - AutoRetrying & ResumedBacklog: 6 (near-cutoff excluded by collection.WithinNMIDunningCutoff!).
	// - NonRecoverable30d: 2 (subNonRec past_due + recent ended recurring; old 90d ended + initial excluded!).
	require.Equal(t, 9, plan.Summary.Recoverable.Count)
	require.Equal(t, 6, plan.Summary.AutoRetrying.Count)
	require.Equal(t, 6, plan.Summary.ResumedBacklog.Count)
	require.Equal(t, 2, plan.Summary.WaitingOnNewCard.Count)
	require.Equal(t, 2, plan.Summary.NonRecoverable30d.Count)

	// "When collection runs" schedules ONLY the 6 auto-retrying resumed cases.
	require.Len(t, plan.Cases, plan.Summary.ResumedBacklog.Count)
	scheduledIDs := map[uuid.UUID]bool{}
	for _, c := range plan.Cases {
		scheduledIDs[uuid.UUID(c.SubscriptionID)] = true
	}
	require.True(t, scheduledIDs[sub0to3])
	require.True(t, scheduledIDs[subFutureDue])
	require.True(t, scheduledIDs[sub4to7])
	require.True(t, scheduledIDs[sub8to14])
	require.True(t, scheduledIDs[sub15Plus])
	require.True(t, scheduledIDs[subNoDecline], "resumed sub with NULL last_decline.action must be counted in resumed_backlog")
	require.False(t, scheduledIDs[subNearCutoff], "resumed sub inside NMI 72h cutoff must not be scheduled for auto-retry")
	require.False(t, scheduledIDs[subFixCard], "fix_payment_method sub must not be scheduled for auto-retry")
	require.False(t, scheduledIDs[subWaitCard], "dunning_wait=payment_method sub must not be scheduled for auto-retry")
	require.False(t, scheduledIDs[subNonRec], "non_recoverable sub must not be scheduled for auto-retry")

	// Aging uses due_at / period_starts_at rather than invoice created_at (import time),
	// clamping slightly future due_at to 0_3d.
	agingByBucket := map[billing.DunningAgeBucket]int{}
	for _, b := range plan.Summary.Aging {
		agingByBucket[b.Bucket] = b.Count
	}
	require.Equal(t, 3, agingByBucket[billing.DunningAge0To3Days], "1d overdue + 3d overdue (NULL action) + future-clamped")
	require.Equal(t, 2, agingByBucket[billing.DunningAge4To7Days], "5d overdue + 6d waiting card")
	require.Equal(t, 1, agingByBucket[billing.DunningAge8To14Days], "10d overdue")
	require.Equal(t, 3, agingByBucket[billing.DunningAge15Plus], "20d overdue + 18d fix_payment_method + 29d near-cutoff")
}

func TestBuildDunningSummary_RetryingWithReissuedCardAgreesWithDunningState(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	farNextBill := now.Add(15 * 24 * time.Hour)
	scheduledRetry := now.Add(24 * time.Hour)
	usd := "USD"

	// A subscription that previously failed with fix_payment_method but whose
	// card was replaced/reissued now has dunning_state='retrying', dunning_wait=NULL,
	// and a scheduled NextCollectionAttemptAt -> must bucket under AutoRetrying
	// (matching dunning_state and dunning_view.go), NOT WaitingOnNewCard.
	reissued := gen.ListRecoverableDunningRow{
		ID:                      uuid.New(),
		CollectionPolicy:        "nmi_schedule",
		DunningState:            strPtr("retrying"),
		UpdatedAt:               now,
		OverdueSince:            timePtr(now.Add(-4 * 24 * time.Hour)),
		WaitingMethod:           boolPtr(false),
		ResumedUnattempted:      boolPtr(false),
		NextCollectionAttemptAt: &scheduledRetry,
		PeriodEndsAt:            &farNextBill,
		LastDeclineAction:       strPtr("fix_payment_method"),
		CadenceMonths:           i32Ptr(1),
		Currency:                &usd,
		MonthlyMrr:              i64Ptr(23_000_000),
	}
	// By contrast, an awaiting_method subscription (dunning_wait='payment_method',
	// NextCollectionAttemptAt=nil) buckets under WaitingOnNewCard.
	awaiting := gen.ListRecoverableDunningRow{
		ID:                 uuid.New(),
		CollectionPolicy:   "nmi_schedule",
		DunningState:       strPtr("awaiting_method"),
		UpdatedAt:          now,
		OverdueSince:       timePtr(now.Add(-3 * 24 * time.Hour)),
		WaitingMethod:      boolPtr(true),
		ResumedUnattempted: boolPtr(false),
		DunningWait:        strPtr("payment_method"),
		PeriodEndsAt:       &farNextBill,
		LastDeclineAction:  strPtr("fix_payment_method"),
		CadenceMonths:      i32Ptr(1),
		Currency:           &usd,
		MonthlyMrr:         i64Ptr(23_000_000),
	}

	summary, err := buildDunningSummary([]gen.ListRecoverableDunningRow{reissued, awaiting}, nil, now)
	require.NoError(t, err)
	require.Equal(t, 2, summary.Recoverable.Count)
	require.Equal(t, 1, summary.AutoRetrying.Count, "retrying sub with scheduled retry must count in AutoRetrying")
	require.Equal(t, 1, summary.WaitingOnNewCard.Count, "only awaiting_method sub must count in WaitingOnNewCard")
}
