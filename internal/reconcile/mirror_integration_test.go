//go:build integration

package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func setupMirrorTestDB(t *testing.T) (context.Context, *db.DB, *pgxpool.Pool, string, billing.MerchantID) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN and OPENRAILS_E2E_DSN are not set")
	}

	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "mirror_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	rc, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{Schema: schema})
	require.NoError(t, err)
	database.SetRiverJobInserter(rc)
	database.SetNoticeDestinations(noPubDestinations{})

	mid := billing.MerchantID(uuid.New())
	_, err = rawPool.Exec(ctx,
		`INSERT INTO `+pgx.Identifier{schema, "merchants"}.Sanitize()+` (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "mir-"+mid.UUID().String()[:8],
	)
	require.NoError(t, err)

	return merchant.WithID(ctx, mid), database, rawPool, schema, mid
}

func seedMirrorPSP(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema string, mid billing.MerchantID, key, rail, env, accountID string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+pgx.Identifier{schema, "psps"}.Sanitize()+` (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, $3, $4, $5, $6)`,
		mid.UUID(), id, key, rail, env, accountID,
	)
	require.NoError(t, err)
	return id
}

type mirrorScheduleRow struct {
	RailSubscriptionKey string
	RailSubscriptionID  string
	Status              string
	CanceledAt          *time.Time
	EndReason           *string
}

func listMirrorSchedulesByPSP(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema string, mid, pspID uuid.UUID, status *string) []mirrorScheduleRow {
	t.Helper()
	rows, err := pool.Query(ctx,
		`SELECT rail_subscription_key, rail_subscription_id, status, canceled_at, end_reason
		 FROM `+pgx.Identifier{schema, "provider_schedules"}.Sanitize()+`
		 WHERE merchant_id = $1 AND psp_id = $2
		   AND ($3::text IS NULL OR status = $3::text)
		 ORDER BY rail_subscription_key`,
		mid, pspID, status,
	)
	require.NoError(t, err)
	defer rows.Close()
	var out []mirrorScheduleRow
	for rows.Next() {
		var r mirrorScheduleRow
		require.NoError(t, rows.Scan(&r.RailSubscriptionKey, &r.RailSubscriptionID, &r.Status, &r.CanceledAt, &r.EndReason))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestProviderScheduleMirrorUpsertAndSanitization(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-1", "nmi", "test", "gw-1")
	stripePSP := seedMirrorPSP(t, ctx, pool, schema, mid, "stripe-1", "stripe", "test", "acct_1")
	ccbillPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "ccbill-1", "ccbill", "test", "900001")

	q := database.Gen(ctx)
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	nextBill := t0.Add(30 * 24 * time.Hour)
	started := t0.Add(-60 * 24 * time.Hour)
	periodStart := t0.Add(-1 * 24 * time.Hour)

	// 1. NMI verbatim upsert with raw_amount, cadence, and sensitive fields in Raw.
	nmiRaw := json.RawMessage(`{
		"source": "nmi_recurring_v5",
		"subscription": {
			"id": "nmi_sub_1",
			"email": "alice@example.com",
			"card_number": "4111111111111111",
			"notes": "leak sk_test_abc1234567890 here",
			"plan": {"id": "plan_pro", "month_frequency": "1"}
		}
	}`)
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), nmiPSP, ProviderNMI, RemoteSubscription{
		RailSubscriptionID: "nmi_sub_1",
		Status:             SubscriptionStatusActive,
		CustomerID:         "vault_42",
		PlanID:             "plan_pro",
		Amount:             "19.99",
		IntervalMonths:     1,
		NextBillingAt:      &nextBill,
		StartedAt:          &started,
		Raw:                nmiRaw,
	}, t0, ObservationSourceRoster, &t0))

	gotNMI, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: nmiPSP, Rail: "nmi", RailSubscriptionID: "nmi_sub_1",
	})
	require.NoError(t, err)
	require.Equal(t, "active", gotNMI.Status)
	require.Nil(t, gotNMI.RawStatus)
	require.NotNil(t, gotNMI.RemoteCustomerRef)
	require.Equal(t, "vault_42", *gotNMI.RemoteCustomerRef)
	require.NotNil(t, gotNMI.RemotePlanID)
	require.Equal(t, "plan_pro", *gotNMI.RemotePlanID)
	require.Nil(t, gotNMI.Amount)
	require.NotNil(t, gotNMI.RawAmount)
	require.Equal(t, "19.99", *gotNMI.RawAmount)
	require.Nil(t, gotNMI.IntervalDays)
	require.NotNil(t, gotNMI.IntervalMonths)
	require.Equal(t, int32(1), *gotNMI.IntervalMonths)
	require.NotNil(t, gotNMI.NextBillingAt)
	require.True(t, gotNMI.NextBillingAt.Equal(nextBill))
	require.NotNil(t, gotNMI.StartedAt)
	require.True(t, gotNMI.StartedAt.Equal(started))
	require.NotNil(t, gotNMI.LastRosterSeenAt)
	require.True(t, gotNMI.LastRosterSeenAt.Equal(t0))

	// Update NMI to paused at t1; stale update at t0-1m must be ignored.
	t1 := t0.Add(time.Hour)
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), nmiPSP, ProviderNMI, RemoteSubscription{
		RailSubscriptionID: "nmi_sub_1",
		Status:             SubscriptionStatusUnknown,
		RawStatus:          "paused",
		Paused:             true,
	}, t1, ObservationSourceProbe, nil))

	staleAt := t0.Add(-time.Minute)
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), nmiPSP, ProviderNMI, RemoteSubscription{
		RailSubscriptionID: "nmi_sub_1",
		Status:             SubscriptionStatusActive,
	}, staleAt, ObservationSourceProbe, nil))

	gotNMI, err = q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: nmiPSP, Rail: "nmi", RailSubscriptionID: "nmi_sub_1",
	})
	require.NoError(t, err)
	require.Equal(t, "paused", gotNMI.Status)
	require.NotNil(t, gotNMI.RawStatus)
	require.Equal(t, "paused", *gotNMI.RawStatus)
	require.True(t, gotNMI.ObservedAt.Equal(t1))
	require.Equal(t, "probe", gotNMI.ObservationSource)
	// Earlier verbatim fields preserved on partial probe.
	require.NotNil(t, gotNMI.RawAmount)
	require.Equal(t, "19.99", *gotNMI.RawAmount)

	// 2. Stripe verbatim upsert: micros conversion, recurring cadence from raw, pause_collection, unpaid -> past_due, incomplete skipped.
	stripeRaw := json.RawMessage(`{
		"id": "sub_stripe_1",
		"status": "active",
		"customer": "cus_123",
		"currency": "usd",
		"current_period_start": ` + fmt.Sprintf("%d", periodStart.Unix()) + `,
		"items": {
			"data": [
				{
					"id": "si_1",
					"price": {
						"id": "price_monthly",
						"unit_amount": 999,
						"currency": "usd",
						"recurring": {"interval": "month", "interval_count": 1}
					}
				},
				{
					"id": "si_2",
					"price": {"id": "price_addon", "unit_amount": 500, "currency": "usd"}
				}
			]
		}
	}`)
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), stripePSP, ProviderStripe, RemoteSubscription{
		RailSubscriptionID: "sub_stripe_1",
		Status:             SubscriptionStatusActive,
		RawStatus:          "active",
		CustomerID:         "cus_123",
		PlanID:             "price_monthly",
		Items:              2,
		AmountCents:        999,
		Currency:           "USD",
		NextBillingAt:      &nextBill,
		LastBilledAt:       &periodStart,
		Raw:                stripeRaw,
	}, t0, ObservationSourceRoster, &t0))

	gotStripe, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: stripePSP, Rail: "stripe", RailSubscriptionID: "sub_stripe_1",
	})
	require.NoError(t, err)
	require.Equal(t, "active", gotStripe.Status)
	require.NotNil(t, gotStripe.Amount)
	require.Equal(t, int64(9_990_000), *gotStripe.Amount)
	require.NotNil(t, gotStripe.Currency)
	require.Equal(t, "USD", *gotStripe.Currency)
	require.NotNil(t, gotStripe.RemoteItemCount)
	require.Equal(t, int32(2), *gotStripe.RemoteItemCount)
	require.NotNil(t, gotStripe.IntervalMonths)
	require.Equal(t, int32(1), *gotStripe.IntervalMonths)
	require.NotNil(t, gotStripe.PeriodStartsAt)
	require.True(t, gotStripe.PeriodStartsAt.Equal(periodStart))

	// Stripe pause_collection maps to paused; unpaid maps to past_due; incomplete is skipped.
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), stripePSP, ProviderStripe, RemoteSubscription{
		RailSubscriptionID: "sub_stripe_paused",
		Status:             SubscriptionStatusActive,
		RawStatus:          "active",
		Raw:                json.RawMessage(`{"id":"sub_stripe_paused","status":"active","pause_collection":{"behavior":"void"}}`),
	}, t0, ObservationSourceWebhook, nil))
	gotPaused, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: stripePSP, Rail: "stripe", RailSubscriptionID: "sub_stripe_paused",
	})
	require.NoError(t, err)
	require.Equal(t, "paused", gotPaused.Status)

	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), stripePSP, ProviderStripe, RemoteSubscription{
		RailSubscriptionID: "sub_stripe_unpaid",
		Status:             SubscriptionStatusExpired,
		RawStatus:          "unpaid",
	}, t0, ObservationSourceWebhook, nil))
	gotUnpaid, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: stripePSP, Rail: "stripe", RailSubscriptionID: "sub_stripe_unpaid",
	})
	require.NoError(t, err)
	require.Equal(t, "past_due", gotUnpaid.Status)

	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), stripePSP, ProviderStripe, RemoteSubscription{
		RailSubscriptionID: "sub_stripe_incomplete",
		Status:             SubscriptionStatusUnknown,
		RawStatus:          "incomplete",
	}, t0, ObservationSourceWebhook, nil))
	_, err = q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: stripePSP, Rail: "stripe", RailSubscriptionID: "sub_stripe_incomplete",
	})
	require.ErrorIs(t, err, pgx.ErrNoRows)

	// 3. CCBill leading-zero normalization shares one rail_subscription_key PK.
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), ccbillPSP, ProviderCCBill, RemoteSubscription{
		RailSubscriptionID: "00123456",
		Status:             SubscriptionStatusActive,
		RawStatus:          "A",
		NextBillingAt:      &nextBill,
	}, t0, ObservationSourceRoster, nil))

	canceledAt := t1
	require.NoError(t, MirrorProviderSchedule(ctx, q, mid.UUID(), ccbillPSP, ProviderCCBill, RemoteSubscription{
		RailSubscriptionID: "123456",
		Status:             SubscriptionStatusCanceled,
		RawStatus:          "Cancellation",
		CanceledAt:         &canceledAt,
		EndReason:          "user",
	}, t1, ObservationSourceWebhook, nil))

	rows := listMirrorSchedulesByPSP(t, ctx, pool, schema, mid.UUID(), ccbillPSP, nil)
	require.Len(t, rows, 1)
	require.Equal(t, "123456", rows[0].RailSubscriptionKey)
	require.Equal(t, "123456", rows[0].RailSubscriptionID)
	require.Equal(t, "canceled", rows[0].Status)
	require.NotNil(t, rows[0].CanceledAt)
	require.True(t, rows[0].CanceledAt.Equal(canceledAt))
	require.NotNil(t, rows[0].EndReason)
	require.Equal(t, "user", *rows[0].EndReason)
}

func TestProviderScheduleMirrorExhaustiveRosterAbsenceAndReappearance(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-roster", "nmi", "test", "gw-roster")
	q := database.Gen(ctx)

	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	nextBill := t0.Add(30 * 24 * time.Hour)

	// Roster 1: 4 active NMI schedules.
	snap1 := &RemoteSnapshot{
		Provider:  ProviderNMI,
		FetchedAt: t0,
		Coverage:  SnapshotCoverage{SubscriptionsExhaustive: true},
		Subscriptions: []RemoteSubscription{
			{RailSubscriptionID: "s1", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
			{RailSubscriptionID: "s2", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
			{RailSubscriptionID: "s3", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
			{RailSubscriptionID: "s4", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
		},
	}
	absent, tripped, err := MirrorProviderSnapshot(ctx, database, mid.UUID(), nmiPSP, snap1, t0, ObservationSourceRoster, 4, RosterBreaker{})
	require.NoError(t, err)
	require.False(t, tripped)
	require.Equal(t, int64(0), absent)

	// Roster 2: s4 disappears (3/4 = 75% >= 10% -> plausible). s4 becomes absent.
	t1 := t0.Add(24 * time.Hour)
	snap2 := &RemoteSnapshot{
		Provider:  ProviderNMI,
		FetchedAt: t1,
		Coverage:  SnapshotCoverage{SubscriptionsExhaustive: true},
		Subscriptions: []RemoteSubscription{
			{RailSubscriptionID: "s1", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
			{RailSubscriptionID: "s2", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
			{RailSubscriptionID: "s3", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
		},
	}
	absent, tripped, err = MirrorProviderSnapshot(ctx, database, mid.UUID(), nmiPSP, snap2, t1, ObservationSourceRoster, 4, RosterBreaker{})
	require.NoError(t, err)
	require.False(t, tripped)
	require.Equal(t, int64(1), absent)

	gotS4, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: nmiPSP, Rail: "nmi", RailSubscriptionID: "s4",
	})
	require.NoError(t, err)
	require.Equal(t, "absent", gotS4.Status)
	require.Equal(t, "roster", gotS4.ObservationSource)
	require.True(t, gotS4.ObservedAt.Equal(t1))

	// Roster 3: s4 re-appears live -> restored to active.
	t2 := t1.Add(time.Hour)
	snap3 := &RemoteSnapshot{
		Provider:  ProviderNMI,
		FetchedAt: t2,
		Coverage:  SnapshotCoverage{SubscriptionsExhaustive: true},
		Subscriptions: []RemoteSubscription{
			{RailSubscriptionID: "s1", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
			{RailSubscriptionID: "s2", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
			{RailSubscriptionID: "s3", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
			{RailSubscriptionID: "s4", Status: SubscriptionStatusActive, NextBillingAt: &nextBill},
		},
	}
	absent, tripped, err = MirrorProviderSnapshot(ctx, database, mid.UUID(), nmiPSP, snap3, t2, ObservationSourceRoster, 4, RosterBreaker{})
	require.NoError(t, err)
	require.False(t, tripped)
	require.Equal(t, int64(0), absent)

	gotS4, err = q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: nmiPSP, Rail: "nmi", RailSubscriptionID: "s4",
	})
	require.NoError(t, err)
	require.Equal(t, "active", gotS4.Status)
	require.NotNil(t, gotS4.LastRosterSeenAt)
	require.True(t, gotS4.LastRosterSeenAt.Equal(t2))

	// Confirmed provider_cancel marks s4 canceled, and a subsequent E_NOT_FOUND probe never downgrades canceled back to absent.
	t3 := t2.Add(time.Hour)
	require.NoError(t, MarkProviderScheduleCanceled(ctx, q, mid.UUID(), nmiPSP, models.RailNMI, "s4", "deleted", &t3, nil, t3, ObservationSourceAction))

	t4 := t3.Add(time.Hour)
	require.NoError(t, MarkProviderScheduleAbsent(ctx, q, mid.UUID(), nmiPSP, models.RailNMI, "s4", t4, ObservationSourceProbe))

	gotS4, err = q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
		MerchantID: mid.UUID(), PspID: nmiPSP, Rail: "nmi", RailSubscriptionID: "s4",
	})
	require.NoError(t, err)
	require.Equal(t, "canceled", gotS4.Status)
	require.Equal(t, "action", gotS4.ObservationSource)
	require.NotNil(t, gotS4.CanceledAt)
	require.True(t, gotS4.CanceledAt.Equal(t3))
}

func TestProviderScheduleMirrorImplausibleRosterDoesNotMarkAbsent(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-trunc", "nmi", "test", "gw-trunc")

	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	nextBill := t0.Add(30 * 24 * time.Hour)

	subs := make([]RemoteSubscription, 0, 15)
	for i := range 15 {
		subs = append(subs, RemoteSubscription{
			RailSubscriptionID: fmt.Sprintf("sub_%02d", i),
			Status:             SubscriptionStatusActive,
			NextBillingAt:      &nextBill,
		})
	}
	_, tripped, err := MirrorProviderSnapshot(ctx, database, mid.UUID(), nmiPSP, &RemoteSnapshot{
		Provider:      ProviderNMI,
		FetchedAt:     t0,
		Coverage:      SnapshotCoverage{SubscriptionsExhaustive: true},
		Subscriptions: subs,
	}, t0, ObservationSourceRoster, 15, RosterBreaker{})
	require.NoError(t, err)
	require.False(t, tripped)

	// Truncated roster: only 1 of 15 returned (6.7% < 10% DefaultBreakerRatio).
	t1 := t0.Add(time.Hour)
	absent, tripped, err := MirrorProviderSnapshot(ctx, database, mid.UUID(), nmiPSP, &RemoteSnapshot{
		Provider:      ProviderNMI,
		FetchedAt:     t1,
		Coverage:      SnapshotCoverage{SubscriptionsExhaustive: true},
		Subscriptions: subs[:1],
	}, t1, ObservationSourceRoster, 15, RosterBreaker{})
	require.NoError(t, err)
	require.True(t, tripped)
	require.Equal(t, int64(0), absent)

	// Every previously mirrored schedule remains active; none marked absent.
	activeStatus := "active"
	activeRows := listMirrorSchedulesByPSP(t, ctx, pool, schema, mid.UUID(), nmiPSP, &activeStatus)
	require.Len(t, activeRows, 15)
}

func TestProviderScheduleMirrorEngineAndSolanaExcluded(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-eng", "nmi", "test", "gw-eng")
	solanaPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "sol-1", "solana", "devnet", "So11111111111111111111111111111111111111112")

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	// 1. Engine-owned subscription must never write to billing.provider_schedules.
	engineSub := &models.Subscription{
		ID:                 uuid.New(),
		MerchantID:         mid.UUID(),
		PspID:              nmiPSP,
		Rail:               models.RailNMI,
		CollectionPolicy:   models.CollectionPolicyEngine,
		RailSubscriptionID: "should_never_mirror",
	}
	require.NoError(t, MirrorSubscriptionRead(ctx, database, engineSub, &PSPRead{
		Terms: &RemoteSubscription{RailSubscriptionID: "should_never_mirror", Status: SubscriptionStatusActive},
	}, now, ObservationSourceProbe))

	rows := listMirrorSchedulesByPSP(t, ctx, pool, schema, mid.UUID(), nmiPSP, nil)
	require.Empty(t, rows)

	// 2. Solana snapshot/schedule must never write to billing.provider_schedules.
	_, _, err := MirrorProviderSnapshot(ctx, database, mid.UUID(), solanaPSP, &RemoteSnapshot{
		Provider:  ProviderSolana,
		FetchedAt: now,
		Subscriptions: []RemoteSubscription{
			{RailSubscriptionID: "pda_1", Status: SubscriptionStatusActive},
		},
	}, now, ObservationSourceRoster, 0, RosterBreaker{})
	require.NoError(t, err)

	solRows := listMirrorSchedulesByPSP(t, ctx, pool, schema, mid.UUID(), solanaPSP, nil)
	require.Empty(t, solRows)

	// 3. Database CHECK constraint itself rejects rail = 'solana'.
	_, err = pool.Exec(ctx,
		`INSERT INTO `+pgx.Identifier{schema, "provider_schedules"}.Sanitize()+`
			(merchant_id, psp_id, rail, rail_subscription_id, status, observed_at, observation_source)
		 VALUES ($1, $2, 'solana', 'pda_1', 'active', $3, 'roster')`,
		mid.UUID(), solanaPSP, now,
	)
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23514", pgErr.Code)
}
