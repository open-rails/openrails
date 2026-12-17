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
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/collection"
)

func TestDunningOf_NMIScheduleRespectsThreeDayCutoff(t *testing.T) {
	t.Parallel()

	periodStart := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	sub := &models.Subscription{
		ID:               uuid.New(),
		Status:           models.StatusPastDue,
		Rail:             models.RailNMI,
		CollectionPolicy: models.CollectionPolicyNMISchedule,
	}

	// Next retry 2 days before NMI's next scheduled rebill: 0 retries shown.
	nowEarly := periodStart.Add(10 * 24 * time.Hour)
	nearNext := periodEnd.Add(-48 * time.Hour)
	view, err := dunningOf(collection.DefaultPolicy, sub, collection.Case{
		InvoiceID:     uuid.New(),
		Due:           periodStart,
		PeriodStart:   periodStart,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		Declines:      1,
		NextAttemptAt: &nearNext,
	}, true, nil, nowEarly)
	require.NoError(t, err)
	require.Nil(t, view.NextRetryAt)
	require.NotNil(t, view.RetriesLeft)
	require.Equal(t, 0, *view.RetriesLeft)
	require.Nil(t, view.FinalRetryAt)

	// Next retry 5 days before NMI's next scheduled rebill (Feb 24):
	// Feb 24 (+2d -> Feb 26 at cutoff, excluded), so 1 retry left with final = Feb 24.
	fiveDaysBefore := periodEnd.Add(-5 * 24 * time.Hour)
	view, err = dunningOf(collection.DefaultPolicy, sub, collection.Case{
		InvoiceID:     uuid.New(),
		Due:           periodStart,
		PeriodStart:   periodStart,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		Declines:      1,
		NextAttemptAt: &fiveDaysBefore,
	}, true, nil, nowEarly)
	require.NoError(t, err)
	require.NotNil(t, view.NextRetryAt)
	require.True(t, view.NextRetryAt.Equal(fiveDaysBefore))
	require.NotNil(t, view.RetriesLeft)
	require.Equal(t, 1, *view.RetriesLeft)
	require.NotNil(t, view.FinalRetryAt)
	require.True(t, view.FinalRetryAt.Equal(fiveDaysBefore))

	// Stale past NextAttemptAt (10 days before periodEnd) while now is 48h before
	// periodEnd (inside 72h cutoff): clamps to now and reports 0 retries, matching
	// isWithinNMIDunningCutoff in DunningSummary and Collection schedule.
	staleNext := periodEnd.Add(-10 * 24 * time.Hour)
	nowInCutoff := periodEnd.Add(-48 * time.Hour)
	view, err = dunningOf(collection.DefaultPolicy, sub, collection.Case{
		InvoiceID:     uuid.New(),
		Due:           periodStart,
		PeriodStart:   periodStart,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		Declines:      0,
		NextAttemptAt: &staleNext,
	}, true, nil, nowInCutoff)
	require.NoError(t, err)
	require.Nil(t, view.NextRetryAt)
	require.NotNil(t, view.RetriesLeft)
	require.Equal(t, 0, *view.RetriesLeft)
	require.Nil(t, view.FinalRetryAt)
	require.True(t, isWithinNMIDunningCutoff(string(sub.CollectionPolicy), &staleNext, &periodEnd, nowInCutoff))

	// Stale past NextAttemptAt (10 days before periodEnd) while now is 5 days
	// before periodEnd (outside 72h cutoff): clamps next to now and projects
	// outlook from now instead of the stale past timestamp.
	nowFiveBefore := periodEnd.Add(-5 * 24 * time.Hour)
	view, err = dunningOf(collection.DefaultPolicy, sub, collection.Case{
		InvoiceID:     uuid.New(),
		Due:           periodStart,
		PeriodStart:   periodStart,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		Declines:      1,
		NextAttemptAt: &staleNext,
	}, true, nil, nowFiveBefore)
	require.NoError(t, err)
	require.NotNil(t, view.NextRetryAt)
	require.True(t, view.NextRetryAt.Equal(nowFiveBefore))
	require.NotNil(t, view.RetriesLeft)
	require.Equal(t, 1, *view.RetriesLeft)
	require.NotNil(t, view.FinalRetryAt)
	require.True(t, view.FinalRetryAt.Equal(nowFiveBefore))

	// Nil NextAttemptAt inside 72h cutoff also reports 0 retries.
	view, err = dunningOf(collection.DefaultPolicy, sub, collection.Case{
		InvoiceID:   uuid.New(),
		Due:         periodStart,
		PeriodStart: periodStart,
		PeriodEnd:   periodEnd,
		Renewal:     true,
		Declines:    0,
	}, true, nil, nowInCutoff)
	require.NoError(t, err)
	require.Nil(t, view.NextRetryAt)
	require.NotNil(t, view.RetriesLeft)
	require.Equal(t, 0, *view.RetriesLeft)
	require.Nil(t, view.FinalRetryAt)
}

func TestDunningOf_CaseWaitPaymentMethodSetsWaitingForNewCard(t *testing.T) {
	t.Parallel()

	periodStart := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	deadline := time.Date(2026, 2, 15, 12, 0, 0, 0, time.UTC)
	sub := &models.Subscription{
		ID:               uuid.New(),
		Status:           models.StatusPastDue,
		Rail:             models.RailNMI,
		CollectionPolicy: models.CollectionPolicyNMISchedule,
	}
	view, err := dunningOf(collection.DefaultPolicy, sub, collection.Case{
		InvoiceID:   uuid.New(),
		Due:         periodStart,
		PeriodStart: periodStart,
		PeriodEnd:   periodEnd,
		Renewal:     true,
		Wait:        collection.WaitPaymentMethod,
		EndsAt:      &deadline,
	}, true, nil, periodStart.Add(5*24*time.Hour))
	require.NoError(t, err)
	require.True(t, view.WaitingForNewCard)
	require.Nil(t, view.NextRetryAt)
	require.NotNil(t, view.FinalRetryAt)
	require.True(t, view.FinalRetryAt.Equal(deadline))
}

func TestApplyRenewalDecline_ResumedBacklogVsReissuedCard(t *testing.T) {
	t.Parallel()

	due := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	resumedAt := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	fixRow := gen.ListRenewalDeclinesRow{
		Declines:   0,
		Reason:     "expired_card",
		LastAction: "fix_payment_method",
	}

	// 1. Resumed backlog case with non-nil NextAttemptAt set by ResumeCollection
	// whose pre-resume decline is fix_payment_method must show WaitingForNewCard
	// and clear NextRetryAt.
	resumedState := models.DunningStateResumedBacklog
	resumedSub := &models.Subscription{
		ID:               uuid.New(),
		Status:           models.StatusPastDue,
		DunningState:     &resumedState,
		Rail:             models.RailNMI,
		CollectionPolicy: models.CollectionPolicyNMISchedule,
	}
	resumedCase := collection.Case{
		InvoiceID:     uuid.New(),
		Due:           due,
		PeriodStart:   due,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		NextAttemptAt: &resumedAt,
		ResumedAt:     &resumedAt,
	}
	resumedView, err := dunningOf(collection.DefaultPolicy, resumedSub, resumedCase, true, nil, resumedAt)
	require.NoError(t, err)
	require.NotNil(t, resumedView.NextRetryAt, "dunningOf initially schedules NextRetryAt before decline overlay")

	applyRenewalDecline(resumedView, resumedSub, resumedCase, true, fixRow)
	require.True(t, resumedView.WaitingForNewCard)
	require.Nil(t, resumedView.NextRetryAt, "waiting-on-card case must not show a scheduled auto-retry")
	require.Nil(t, resumedView.FinalRetryAt)
	require.NotNil(t, resumedView.LastFailureReason)
	require.Equal(t, billing.DeclineReason("expired_card"), *resumedView.LastFailureReason)

	// 2. Live case whose card was reissued/replaced (dunning_state=retrying,
	// NextAttemptAt != nil, not resumed_backlog) keeps its scheduled retry and
	// does NOT flip back to WaitingForNewCard.
	retryingState := models.DunningStateRetrying
	reissuedSub := &models.Subscription{
		ID:               uuid.New(),
		Status:           models.StatusPastDue,
		DunningState:     &retryingState,
		Rail:             models.RailNMI,
		CollectionPolicy: models.CollectionPolicyNMISchedule,
	}
	reissuedCase := collection.Case{
		InvoiceID:     uuid.New(),
		Due:           due,
		PeriodStart:   due,
		PeriodEnd:     periodEnd,
		Renewal:       true,
		Declines:      1,
		NextAttemptAt: &resumedAt,
	}
	reissuedView, err := dunningOf(collection.DefaultPolicy, reissuedSub, reissuedCase, true, nil, resumedAt)
	require.NoError(t, err)

	applyRenewalDecline(reissuedView, reissuedSub, reissuedCase, true, gen.ListRenewalDeclinesRow{
		Declines:   1,
		Reason:     "expired_card",
		LastAction: "fix_payment_method",
	})
	require.False(t, reissuedView.WaitingForNewCard)
	require.NotNil(t, reissuedView.NextRetryAt)

	// 3. Reissued card inside NMI's 3-day cutoff still keeps WaitingForNewCard=false
	// because c.NextAttemptAt is non-nil on the case.
	nearCutoff := periodEnd.Add(-48 * time.Hour)
	cutoffCase := reissuedCase
	cutoffCase.NextAttemptAt = &nearCutoff
	cutoffView, err := dunningOf(collection.DefaultPolicy, reissuedSub, cutoffCase, true, nil, resumedAt)
	require.NoError(t, err)
	require.Nil(t, cutoffView.NextRetryAt)

	applyRenewalDecline(cutoffView, reissuedSub, cutoffCase, true, gen.ListRenewalDeclinesRow{
		Declines:   1,
		Reason:     "expired_card",
		LastAction: "fix_payment_method",
	})
	require.False(t, cutoffView.WaitingForNewCard)
}

func TestDunningOf_ExposesSmartRetryMetadataAndClearsOnAwaitMethod(t *testing.T) {
	t.Parallel()

	due := time.Date(2026, 9, 1, 18, 0, 0, 0, time.UTC)
	periodEnd := due.Add(30 * 24 * time.Hour)
	nextRetry := time.Date(2026, 9, 4, 12, 42, 0, 0, time.UTC)
	sub := &models.Subscription{
		ID:               uuid.New(),
		Status:           models.StatusPastDue,
		Rail:             models.RailStripe,
		CollectionPolicy: models.CollectionPolicyEngine,
	}
	c := collection.Case{
		InvoiceID:       uuid.New(),
		Due:             due,
		PeriodStart:     due,
		PeriodEnd:       periodEnd,
		Renewal:         true,
		Declines:        1,
		NextAttemptAt:   &nextRetry,
		RetryReason:     billing.DunningRetryReasonPaydayWindow,
		ScheduledWindow: "Fri 08:42 America/New_York (payday)",
	}
	view, err := dunningOf(collection.DefaultPolicy, sub, c, true, nil, due.Add(time.Hour))
	require.NoError(t, err)
	require.NotNil(t, view.RetryReason)
	require.Equal(t, billing.DunningRetryReasonPaydayWindow, *view.RetryReason)
	require.NotNil(t, view.ScheduledWindow)
	require.Equal(t, "Fri 08:42 America/New_York (payday)", *view.ScheduledWindow)

	// Waiting on a new card must not expose a scheduled retry reason/window.
	waitCase := c
	waitCase.Wait = collection.WaitPaymentMethod
	waitCase.NextAttemptAt = nil
	waitView, err := dunningOf(collection.DefaultPolicy, sub, waitCase, true, nil, due.Add(time.Hour))
	require.NoError(t, err)
	require.True(t, waitView.WaitingForNewCard)
	require.Nil(t, waitView.RetryReason)
	require.Nil(t, waitView.ScheduledWindow)
}

func TestDunningViews_PreResumeDeclinesRenewalsAndStartedSort(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "dunning_view_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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
		mid.UUID(), "dv-"+uuid.NewString()[:8])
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

	dueAt := now.Add(-20 * 24 * time.Hour) // 20 days overdue (> 15d / 360h)
	periodStart := dueAt.AddDate(0, -1, 0)
	nextPeriodEnd := dueAt.AddDate(0, 1, 0)
	resumedAt := now.Add(-1 * time.Hour)

	custFix, subFix, invFix := uuid.New(), uuid.New(), uuid.New()
	custRetry, subRetry, invRetry := uuid.New(), uuid.New(), uuid.New()
	custEnded, subEnded := uuid.New(), uuid.New()

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		for _, cid := range []uuid.UUID{custFix, custRetry, custEnded} {
			if _, err := tx.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
		}
		// 1. Resumed past_due sub whose historical pre-resume decline was expired_card (fix_payment_method).
		if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription,
			current_period_starts_at, current_period_ends_at, started_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'past_due', 'nmi', 'nmi_schedule', true, $7, $8, $9, $10, $10)`,
			mid.UUID(), subFix, custFix, pspID, prodID, priceID, periodStart, dueAt, now.Add(-60*24*time.Hour), now.Add(-5*time.Hour)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
			merchant_id, id, customer_id, subscription_id, number, origin, subscription_bill_kind, collection_owner,
			status, payment_status, collection_method, currency, subtotal, total,
			period_starts_at, period_ends_at, due_at, next_collection_attempt_at, dunning_declines, dunning_transient_declines, dunning_resumed_at, finalized_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, 1, 'subscription', 'renewal', 'nmi_schedule',
			'open', 'requires_payment_method', 'charge_automatically', 'USD', 20000000, 20000000,
			$5, $6, $5, $7, 0, 0, $7, $7, $7, $7)`,
			mid.UUID(), invFix, custFix, subFix, dueAt, nextPeriodEnd, resumedAt); err != nil {
			return err
		}
		// Decline happened BEFORE dunning_resumed_at.
		if _, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
			merchant_id, id, customer_id, subscription_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
			amount, currency, attempted_at, renewal_due_at, step, outcome, decline_cause, reason, action
		) VALUES ($1, $2, $3, $4, $5, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
			20000000, 'USD', $6, $7, '', 'declined', 'issuer', 'expired_card', 'fix_payment_method')`,
			mid.UUID(), uuid.New(), custFix, subFix, pspID, dueAt.Add(time.Hour), dueAt); err != nil {
			return err
		}

		// 2. Resumed past_due sub whose historical pre-resume decline was insufficient_funds (retry).
		if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription,
			current_period_starts_at, current_period_ends_at, started_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'past_due', 'nmi', 'nmi_schedule', true, $7, $8, $9, $10, $10)`,
			mid.UUID(), subRetry, custRetry, pspID, prodID, priceID, periodStart, dueAt, now.Add(-30*24*time.Hour), now.Add(-4*time.Hour)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.invoices (
			merchant_id, id, customer_id, subscription_id, number, origin, subscription_bill_kind, collection_owner,
			status, payment_status, collection_method, currency, subtotal, total,
			period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines, dunning_resumed_at, finalized_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, 2, 'subscription', 'renewal', 'nmi_schedule',
			'open', 'requires_payment_method', 'charge_automatically', 'USD', 20000000, 20000000,
			$5, $6, $5, 0, 0, $7, $7, $7, $7)`,
			mid.UUID(), invRetry, custRetry, subRetry, dueAt, nextPeriodEnd, resumedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
			merchant_id, id, customer_id, subscription_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
			amount, currency, attempted_at, renewal_due_at, step, outcome, decline_cause, reason, action
		) VALUES ($1, $2, $3, $4, $5, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
			20000000, 'USD', $6, $7, '', 'declined', 'issuer', 'insufficient_funds', 'retry')`,
			mid.UUID(), uuid.New(), custRetry, subRetry, pspID, dueAt.Add(time.Hour), dueAt); err != nil {
			return err
		}

		// 3. Imported ended sub with started_at IS NULL and newer created_at (today) + old >15d missed renewal.
		if _, err := tx.Exec(ctx, `INSERT INTO billing.subscriptions (
			merchant_id, id, customer_id, psp_id, product_id, price_id, status, end_reason, rail, collection_policy, card_subscription,
			started_at, ended_at, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'ended', 'dunning_exhausted', 'nmi', 'nmi_schedule', true, NULL, $7, $8, $8)`,
			mid.UUID(), subEnded, custEnded, pspID, prodID, priceID, dueAt.Add(16*24*time.Hour), now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO billing.payment_attempts (
			merchant_id, id, customer_id, subscription_id, psp_id, rail, kind, owner, card_entry, source, observed_via,
			amount, currency, attempted_at, renewal_due_at, step, outcome, decline_cause, reason, action
		) VALUES ($1, $2, $3, $4, $5, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull',
			20000000, 'USD', $6, $7, '', 'declined', 'issuer', 'insufficient_funds', 'retry')`,
			mid.UUID(), uuid.New(), custEnded, subEnded, pspID, dueAt.Add(time.Hour), dueAt)
		return err
	})
	require.NoError(t, err)

	// 1. DunningViews exposes pre-resume decline reasons AND marks fix_payment_method as WaitingForNewCard.
	repo := NewSubscriptionRepo(database)
	sFix, err := repo.GetByID(mctx, subFix)
	require.NoError(t, err)
	sRetry, err := repo.GetByID(mctx, subRetry)
	require.NoError(t, err)

	views, err := DunningViews(mctx, database, controls.View{DB: database}, []*models.Subscription{sFix, sRetry}, nil, clockwork.NewFakeClockAt(now))
	require.NoError(t, err)

	vFix := views[subFix]
	require.NotNil(t, vFix)
	require.NotNil(t, vFix.LastFailureReason)
	require.Equal(t, billing.DeclineReason("expired_card"), *vFix.LastFailureReason)
	require.True(t, vFix.WaitingForNewCard, "fix_payment_method decline must classify as WaitingForNewCard")
	require.Nil(t, vFix.NextRetryAt, "waiting-on-card resumed case must not expose a scheduled auto-retry")
	require.Equal(t, 0, vFix.Attempts, "pre-resume provider declines do not spend resumed case attempts")

	vRetry := views[subRetry]
	require.NotNil(t, vRetry)
	require.NotNil(t, vRetry.LastFailureReason)
	require.Equal(t, billing.DeclineReason("insufficient_funds"), *vRetry.LastFailureReason)
	require.False(t, vRetry.WaitingForNewCard)

	// 2. ListRenewals keeps >15d overdue active past_due renewal cycles "open", while ended subs are "lost".
	renewals, err := database.Gen(mctx).ListRenewals(mctx, gen.ListRenewalsParams{
		MerchantID:            mid.UUID(),
		SubscriptionIds:       []uuid.UUID{subFix, subEnded},
		Now:                   now,
		EngineDeadlineSeconds: 3600,
		SolanaDeadlineSeconds: 3600,
		RowLimit:              10,
	})
	require.NoError(t, err)
	outcomeBySub := map[uuid.UUID]string{}
	for _, r := range renewals {
		outcomeBySub[r.SubscriptionID] = r.Outcome
	}
	require.Equal(t, "open", outcomeBySub[subFix], "active past_due cycle >15d overdue must remain open")
	require.Equal(t, "lost", outcomeBySub[subEnded], "ended subscription cycle >15d overdue is lost")

	// 3. ListSubscribers with sort=started_at puts dated subscriptions first (newest started_at first)
	// and NULL started_at rows last across keyset pages.
	page1, err := repo.ListSubscribers(mctx, GetSubscriptionsFilters{Sort: billing.SubscriptionSortStartedAt}, billing.PageRequest{Limit: 1})
	require.NoError(t, err)
	require.Len(t, page1.Items, 1)
	require.Equal(t, subRetry, page1.Items[0].ID, "most recently started subscription comes first")
	require.True(t, page1.HasMore)

	page2, err := repo.ListSubscribers(mctx, GetSubscriptionsFilters{Sort: billing.SubscriptionSortStartedAt}, billing.PageRequest{Limit: 1, Cursor: page1.Next})
	require.NoError(t, err)
	require.Len(t, page2.Items, 1)
	require.Equal(t, subFix, page2.Items[0].ID, "older started subscription comes second")
	require.True(t, page2.HasMore)

	page3, err := repo.ListSubscribers(mctx, GetSubscriptionsFilters{Sort: billing.SubscriptionSortStartedAt}, billing.PageRequest{Limit: 1, Cursor: page2.Next})
	require.NoError(t, err)
	require.Len(t, page3.Items, 1)
	require.Equal(t, subEnded, page3.Items[0].ID, "NULL started_at row comes last despite newer created_at")
	require.False(t, page3.HasMore)
}
