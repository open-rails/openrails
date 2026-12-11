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

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }
func i32Ptr(v int32) *int32   { return &v }
func i64Ptr(v int64) *int64   { return &v }

func TestBuildDunningSummary_ThreeWaySplitAndAging(t *testing.T) {
	t.Parallel()

	recoverableRows := []gen.SummarizeRecoverableDunningRow{
		{
			Category:          strPtr("retry"),
			IsResumedBacklog:  boolPtr(false),
			AgeBucket:         strPtr("0_3d"),
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(3),
			MonthlyMrr:        i64Ptr(30_000_000), // $30.00
		},
		{
			Category:          strPtr("retry"),
			IsResumedBacklog:  boolPtr(true),
			AgeBucket:         strPtr("15d_plus"),
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(5),
			MonthlyMrr:        i64Ptr(50_000_000), // $50.00
		},
		{
			Category:          strPtr("fix_payment_method"),
			IsResumedBacklog:  boolPtr(false),
			AgeBucket:         strPtr("4_7d"),
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(2),
			MonthlyMrr:        i64Ptr(25_000_000), // $25.00
		},
		{
			Category:          strPtr("fix_payment_method"),
			IsResumedBacklog:  boolPtr(false),
			AgeBucket:         strPtr("8_14d"),
			Currency:          strPtr("EUR"),
			SubscriptionCount: i32Ptr(1),
			MonthlyMrr:        i64Ptr(15_000_000), // €15.00
		},
		// Unpriced past_due sub still increments count without adding a currency entry.
		{
			Category:          strPtr("retry"),
			IsResumedBacklog:  boolPtr(false),
			AgeBucket:         strPtr("0_3d"),
			Currency:          nil,
			SubscriptionCount: i32Ptr(1),
			MonthlyMrr:        i64Ptr(0),
		},
	}

	nonRecoverableRows := []gen.SummarizeNonRecoverableChurn30dRow{
		{
			Currency:          strPtr("USD"),
			SubscriptionCount: i32Ptr(4),
			MonthlyMrr:        i64Ptr(40_000_000), // $40.00
		},
	}

	summary, err := buildDunningSummary(recoverableRows, nonRecoverableRows)
	require.NoError(t, err)

	// Recoverable total excludes non-recoverable 30d churn completely.
	require.Equal(t, 12, summary.Recoverable.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("15"), Currency: catalog.Currency("EUR")},
		{Amount: catalog.Decimal("105"), Currency: catalog.Currency("USD")},
	}, summary.Recoverable.MRR)

	// Auto-retrying includes resumed_backlog + unpriced retry.
	require.Equal(t, 9, summary.AutoRetrying.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("80"), Currency: catalog.Currency("USD")},
	}, summary.AutoRetrying.MRR)

	// Resumed backlog subset.
	require.Equal(t, 5, summary.ResumedBacklog.Count)
	require.Equal(t, []billing.CurrencyAmount{
		{Amount: catalog.Decimal("50"), Currency: catalog.Currency("USD")},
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

	// Aging buckets always appear in canonical order.
	require.Len(t, summary.Aging, 4)
	require.Equal(t, billing.DunningAge0To3Days, summary.Aging[0].Bucket)
	require.Equal(t, 4, summary.Aging[0].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("30"), Currency: catalog.Currency("USD")}}, summary.Aging[0].MRR)

	require.Equal(t, billing.DunningAge4To7Days, summary.Aging[1].Bucket)
	require.Equal(t, 2, summary.Aging[1].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("25"), Currency: catalog.Currency("USD")}}, summary.Aging[1].MRR)

	require.Equal(t, billing.DunningAge8To14Days, summary.Aging[2].Bucket)
	require.Equal(t, 1, summary.Aging[2].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("15"), Currency: catalog.Currency("EUR")}}, summary.Aging[2].MRR)

	require.Equal(t, billing.DunningAge15Plus, summary.Aging[3].Bucket)
	require.Equal(t, 5, summary.Aging[3].Count)
	require.Equal(t, []billing.CurrencyAmount{{Amount: catalog.Decimal("50"), Currency: catalog.Currency("USD")}}, summary.Aging[3].MRR)
}

func TestBuildDunningSummary_EmptyReturnsNonNilSlices(t *testing.T) {
	t.Parallel()

	summary, err := buildDunningSummary(nil, nil)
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

	resumed := []gen.BillingSubscription{
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "past_due", CurrentPeriodStartsAt: &recent},
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "past_due", CurrentPeriodStartsAt: &recent},
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "past_due", CurrentPeriodStartsAt: &recent},
	}
	unread := []gen.BillingSubscription{
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "active", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: &recent},
		{ID: uuid.New(), CustomerID: uuid.New(), Status: "active", CollectionPolicy: "nmi_schedule", CurrentPeriodStartsAt: &stale},
	}

	cases, truncated := buildDunningPlanCases(resumed, unread, 2, now)
	require.False(t, truncated)
	require.Len(t, cases, 5)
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
	seedResumed := func(dueAt time.Time, subStatus, dunningWait, declineAction string) uuid.UUID {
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
				merchant_id, id, customer_id, psp_id, product_id, price_id, status, sub_status, rail, collection_policy, card_subscription,
				current_period_starts_at, current_period_ends_at, started_at, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, 'past_due', $7, 'nmi', 'nmi_schedule', true, $8, $9, $8, $10, $10)`,
				mid.UUID(), subID, custID, pspID, prodID, priceID, subStatus, periodStart, dueAt, now); err != nil {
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

	plan, err := ResumedBacklogPlan(mctx, database, mid.UUID(), now)
	require.NoError(t, err)

	// Summary counts: 6 auto-retrying resumed (including NULL last_decline.action) + 2 waiting on new card = 8 recoverable (non_recoverable excluded).
	require.Equal(t, 8, plan.Summary.Recoverable.Count)
	require.Equal(t, 6, plan.Summary.AutoRetrying.Count)
	require.Equal(t, 6, plan.Summary.ResumedBacklog.Count)
	require.Equal(t, 2, plan.Summary.WaitingOnNewCard.Count)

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
	require.Equal(t, 2, agingByBucket[billing.DunningAge15Plus], "20d overdue + 18d fix_payment_method")
}
