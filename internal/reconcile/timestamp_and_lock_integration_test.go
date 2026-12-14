//go:build integration

package reconcile

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

func TestReprojectHistoricalEndedAt_IgnoresFutureRolledPeriodEnd(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-hist-end", "nmi", "live", "gw-hist-end")
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	ref := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	futureEnd := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	started := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	prodID, priceID := uuid.New(), uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements)
		 VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
		 VALUES ($1, $2, $3, 'pro-mo', 'price_pro_mo', 'fixed', 20000000, 'USD', 1, false, 1, 0)`,
		mid.UUID(), priceID, prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("psp_sync_state")+` (merchant_id, psp_id, read_at) VALUES ($1, $2, $3)`,
		mid.UUID(), pspID, ref)
	require.NoError(t, err)

	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(ref))

	seedSub := func(refID string, canceledAt *time.Time) (uuid.UUID, *models.Subscription) {
		t.Helper()
		custID, subID := uuid.New(), uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_ends_at, canceled_at, provider_read_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'active', $8, $9, $10, $11)`,
			mid.UUID(), subID, custID, prodID, priceID, pspID, refID, started, futureEnd, canceledAt, ref)
		require.NoError(t, err)
		require.NoError(t, subscriptionlog.AppendFact(ctx, database.Gen(ctx), subscriptionlog.FactParams{
			MerchantID:     mid.UUID(),
			SubscriptionID: subID,
			FactType:       subscriptionlog.FactImportDeclared,
			EffectiveAt:    started,
			ObservedAt:     started,
			DedupeKey:      "import_declared:" + refID,
			Source:         "import",
			Payload: map[string]any{
				"collection_policy":      string(models.CollectionPolicyNMISchedule),
				"rail":                   string(models.RailNMI),
				"rail_subscription_id":   refID,
				"price_id":               priceID.String(),
				"product_id":             prodID.String(),
				"status":                 string(models.StatusActive),
				"started_at":             started,
				"current_period_ends_at": futureEnd,
			},
		}))
		sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
		require.NoError(t, err)
		return custID, sub
	}

	t.Run("uses latest charge + cycle over future-rolled current_period_ends_at", func(t *testing.T) {
		custID, sub := seedSub("sub-hist-charge", nil)
		lastPay := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
		want := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
		invID := uuid.New()
		_, err := pool.Exec(ctx,
			`INSERT INTO `+tbl("invoices")+` (merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner)
			 VALUES ($1, $2, $3, 'checkout', 'paid', 'succeeded', 'USD', 20000000, 20000000, 100, $4, $4, 'charge_automatically', 'nmi_schedule')`,
			mid.UUID(), invID, custID, lastPay)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("payments")+` (merchant_id, id, customer_id, channel, rail, psp_id, subscription_id, invoice_id, amount, currency, occurred_at, transaction_id)
			 VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, $6, 20000000, 'USD', $7, 'txn-hist-1')`,
			mid.UUID(), uuid.New(), custID, pspID, sub.ID, invID, lastPay)
		require.NoError(t, err)
		require.NoError(t, MarkProviderScheduleCanceled(ctx, database.Gen(ctx), mid.UUID(), pspID, models.RailNMI, "sub-hist-charge", "deleted", nil, nil, ref, ObservationSourceProbe))

		res, err := lc.ReprojectAndSync(ctx, database, sub.ID, ref, subscriptions.ReprojectOptions{CheckAccess: true, IgnorePSPStale: true})
		require.NoError(t, err)
		require.Equal(t, models.StatusEnded, res.After.Status)
		require.NotNil(t, res.After.EndedAt)
		require.True(t, res.After.EndedAt.Equal(want), "got %s want %s", res.After.EndedAt, want)
	})

	t.Run("uses latest paid bill period_ends_at over future-rolled current_period_ends_at", func(t *testing.T) {
		custID, sub := seedSub("sub-hist-bill", nil)
		billStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		billEnd := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		_, err := pool.Exec(ctx,
			`INSERT INTO `+tbl("invoices")+` (merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner, subscription_id, period_starts_at, period_ends_at, due_at)
			 VALUES ($1, $2, $3, 'subscription', 'paid', 'succeeded', 'USD', 20000000, 20000000, 101, $4, $4, 'charge_automatically', 'nmi_schedule', $5, $4, $6, $4)`,
			mid.UUID(), uuid.New(), custID, billStart, sub.ID, billEnd)
		require.NoError(t, err)
		require.NoError(t, MarkProviderScheduleCanceled(ctx, database.Gen(ctx), mid.UUID(), pspID, models.RailNMI, "sub-hist-bill", "deleted", nil, nil, ref, ObservationSourceProbe))

		res, err := lc.ReprojectAndSync(ctx, database, sub.ID, ref, subscriptions.ReprojectOptions{CheckAccess: true, IgnorePSPStale: true})
		require.NoError(t, err)
		require.Equal(t, models.StatusEnded, res.After.Status)
		require.NotNil(t, res.After.EndedAt)
		require.True(t, res.After.EndedAt.Equal(billEnd), "got %s want %s", res.After.EndedAt, billEnd)
	})

	t.Run("uses provider canceled_at over future-rolled current_period_ends_at when no earlier paid end exists", func(t *testing.T) {
		canceledAt := time.Date(2026, 9, 15, 4, 0, 0, 0, time.UTC)
		_, sub := seedSub("sub-hist-canceled", &canceledAt)
		require.NoError(t, MirrorProviderSchedule(ctx, database.Gen(ctx), mid.UUID(), pspID, ProviderNMI, RemoteSubscription{
			RailSubscriptionID: "sub-hist-canceled",
			Status:             SubscriptionStatusCanceled,
			CanceledAt:         &canceledAt,
		}, ref, ObservationSourceProbe, nil))

		res, err := lc.ReprojectAndSync(ctx, database, sub.ID, ref, subscriptions.ReprojectOptions{CheckAccess: true, IgnorePSPStale: true})
		require.NoError(t, err)
		require.Equal(t, models.StatusEnded, res.After.Status)
		require.NotNil(t, res.After.EndedAt)
		require.True(t, res.After.EndedAt.Equal(canceledAt), "got %s want %s", res.After.EndedAt, canceledAt)
	})
}

func TestReprojectAndSync_PreservesProviderCanceledAtAndNilPeriodStart(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	ccbillPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "ccbill-ad", "ccbill", "live", "900000")
	nmiPSP := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-ad", "nmi", "live", "gw-ad")
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	started := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	prodID := uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements)
		 VALUES ($1, $2, 'vip', 'VIP', 1, false, ARRAY['vip:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("psp_sync_state")+` (merchant_id, psp_id, read_at) VALUES ($1, $2, $4), ($1, $3, $4)`,
		mid.UUID(), ccbillPSP, nmiPSP, now)
	require.NoError(t, err)

	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))

	t.Run("preserves ProviderCanceledAt on CancelAtPeriodEnd transition", func(t *testing.T) {
		custID, subID := uuid.New(), uuid.New()
		periodStart := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
		providerCancelAt := time.Date(2026, 12, 2, 10, 15, 0, 0, time.UTC)

		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'nmi-cape-1', 'active', $6, $7, $8, $9, true)`,
			mid.UUID(), subID, custID, prodID, nmiPSP, started, periodStart, periodEnd, now)
		require.NoError(t, err)

		require.NoError(t, MirrorProviderSchedule(ctx, database.Gen(ctx), mid.UUID(), nmiPSP, ProviderNMI, RemoteSubscription{
			RailSubscriptionID: "nmi-cape-1",
			Status:             SubscriptionStatusActive,
			RawStatus:          "paused",
			Paused:             true,
		}, providerCancelAt, ObservationSourceProbe, nil))

		res, err := lc.ReprojectAndSync(ctx, database, subID, now, subscriptions.ReprojectOptions{CheckAccess: true, IgnorePSPStale: true})
		require.NoError(t, err)
		require.True(t, res.Changed)

		after, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
		require.NoError(t, err)
		require.Equal(t, models.StatusActive, after.Status)
		require.True(t, after.CancelAtPeriodEnd)
		require.NotNil(t, after.CanceledAt)
		require.True(t, after.CanceledAt.Equal(providerCancelAt), "got %s want %s", after.CanceledAt, providerCancelAt)
	})

	t.Run("preserves ProviderCanceledAt on StatusEnded transition", func(t *testing.T) {
		custID, subID := uuid.New(), uuid.New()
		periodStart := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
		providerCancelAt := time.Date(2026, 12, 2, 10, 15, 0, 0, time.UTC)

		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, 'ccbill', 'provider', true, 'cc-end-1', 'active', $6, $7, $8, $9, true)`,
			mid.UUID(), subID, custID, prodID, ccbillPSP, started, periodStart, periodEnd, now)
		require.NoError(t, err)

		require.NoError(t, MirrorProviderSchedule(ctx, database.Gen(ctx), mid.UUID(), ccbillPSP, ProviderCCBill, RemoteSubscription{
			RailSubscriptionID: "cc-end-1",
			Status:             SubscriptionStatusCanceled,
			RawStatus:          "CANCELLATION",
			EndReason:          string(lifecycle.EndUser),
			CanceledAt:         &providerCancelAt,
			NextBillingAt:      &periodEnd,
		}, now, ObservationSourceProbe, nil))

		res, err := lc.ReprojectAndSync(ctx, database, subID, now, subscriptions.ReprojectOptions{CheckAccess: true, IgnorePSPStale: true})
		require.NoError(t, err)
		require.True(t, res.Changed)

		after, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
		require.NoError(t, err)
		require.Equal(t, models.StatusEnded, after.Status)
		require.NotNil(t, after.CanceledAt)
		require.True(t, after.CanceledAt.Equal(providerCancelAt), "got %s want %s", after.CanceledAt, providerCancelAt)
	})

	t.Run("first period from schedule with unknown cycle leaves current_period_starts_at NULL", func(t *testing.T) {
		custID, subID := uuid.New(), uuid.New()
		nextBill := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)

		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, 'ccbill', 'provider', true, 'cc-nil-start-1', 'active', $6, NULL, NULL, $7, true)`,
			mid.UUID(), subID, custID, prodID, ccbillPSP, started, now)
		require.NoError(t, err)

		require.NoError(t, MirrorProviderSchedule(ctx, database.Gen(ctx), mid.UUID(), ccbillPSP, ProviderCCBill, RemoteSubscription{
			RailSubscriptionID: "cc-nil-start-1",
			Status:             SubscriptionStatusActive,
			NextBillingAt:      &nextBill,
		}, now, ObservationSourceProbe, nil))

		res, err := lc.ReprojectAndSync(ctx, database, subID, now, subscriptions.ReprojectOptions{CheckAccess: true, IgnorePSPStale: true})
		require.NoError(t, err)
		require.True(t, res.Changed)

		after, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
		require.NoError(t, err)
		require.Nil(t, after.CurrentPeriodStartsAt, "must keep current_period_starts_at NULL instead of fabricating now")
		require.NotNil(t, after.CurrentPeriodEndsAt)
		require.True(t, after.CurrentPeriodEndsAt.Equal(nextBill))
	})
}

func TestReadAgreement_HydratesAcceptedAt(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-mandate", "nmi", "live", "gw-mandate")
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	laterSaleAt := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	earlierSaleAt := time.Date(2026, 7, 5, 9, 0, 0, 0, time.UTC)

	prodID, custID, vaultID, pmID, subID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements)
		 VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("card_vaults")+` (merchant_id, id, psp_id, kind) VALUES ($1, $2, $3, 'nmi')`,
		mid.UUID(), vaultID, pspID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("payment_methods")+` (merchant_id, id, customer_id, rail, psp_id, custodian, card_vault_id, rail_method_ref, card_brand, card_last4, charge_via, status)
		 VALUES ($1, $2, $3, 'nmi', $4, 'nmi', $5, 'vault-1', 'visa', '4242', 'pan_proxy', 'active')`,
		mid.UUID(), pmID, custID, pspID, vaultID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, payment_method_id, status, started_at, provider_read_at)
		 VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'sched-mandate-1', $6, 'active', $7, $8)`,
		mid.UUID(), subID, custID, prodID, pspID, pmID, earlierSaleAt, now)
	require.NoError(t, err)

	// 1. CreateMandate hydrates accepted_at with anchorAt (laterSaleAt), not NULL or now.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return ReadRecurringAgreement(ctx, database.NewWithPgxTx(tx), subID, []RemoteTransaction{
			{TransactionID: "txn-200", SubscriptionID: "sched-mandate-1", Type: TransactionTypeSale, Success: true, OccurredAt: laterSaleAt},
		}, now)
	}))

	var initTxn *string
	var acceptedAt *time.Time
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT initial_transaction_id, accepted_at FROM `+tbl("mandates")+` WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
		mid.UUID(), subID).Scan(&initTxn, &acceptedAt))
	require.NotNil(t, initTxn)
	require.Equal(t, "txn-200", *initTxn)
	require.NotNil(t, acceptedAt)
	require.True(t, acceptedAt.Equal(laterSaleAt), "CreateMandate accepted_at = %s, want %s", acceptedAt, laterSaleAt)

	// 2. ReplaceMandate hydrates accepted_at with earlierSaleAt, not sync-time now.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return ReadRecurringAgreement(ctx, database.NewWithPgxTx(tx), subID, []RemoteTransaction{
			{TransactionID: "txn-200", SubscriptionID: "sched-mandate-1", Type: TransactionTypeSale, Success: true, OccurredAt: laterSaleAt},
			{TransactionID: "txn-100", SubscriptionID: "sched-mandate-1", Type: TransactionTypeSale, Success: true, OccurredAt: earlierSaleAt},
		}, now)
	}))

	require.NoError(t, pool.QueryRow(ctx,
		`SELECT initial_transaction_id, accepted_at FROM `+tbl("mandates")+` WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
		mid.UUID(), subID).Scan(&initTxn, &acceptedAt))
	require.NotNil(t, initTxn)
	require.Equal(t, "txn-100", *initTxn)
	require.NotNil(t, acceptedAt)
	require.True(t, acceptedAt.Equal(earlierSaleAt), "ReplaceMandate accepted_at = %s, want %s", acceptedAt, earlierSaleAt)
}

func TestSettleHotWindow_PreventsSyncDayMRRLine(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-mrr-hw", "nmi", "live", "gw-mrr-hw")
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	readAt := now.Add(-1 * time.Hour)
	started := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	lastPaid := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	nextBill := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	prodID, priceID, custID, subID, invID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements)
		 VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, provider_owned, provider_psp_id, provider_snapshot, provider_access_default, archived, revision, edits)
		 VALUES ($1, $2, $3, 'pro-mo', 'price_pro_mrr', 'fixed', 20000000, 'USD', 1, true, $4, jsonb_build_object('psp_id', ($4::uuid)::text), true, false, 1, 0)`,
		mid.UUID(), priceID, prodID, pspID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, terms_source, terms_price_id, terms_amount, terms_currency, terms_cadence_hours, terms_cadence_months, terms_anchor_at, terms_due_at, provider_read_at, provider_access_default_snapshot)
		 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-mrr-1', 'active', $7, 'provider', $5, 20000000, 'USD', 0, 1, $7, $8, $9, true)`,
		mid.UUID(), subID, custID, prodID, priceID, pspID, started, nextBill, readAt)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("invoices")+` (merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, total, number, finalized_at, completed_at, collection_method, collection_owner, subscription_id, period_starts_at, period_ends_at, due_at)
		 VALUES ($1, $2, $3, 'subscription', 'paid', 'succeeded', 'USD', 20000000, 20000000, 201, $4, $4, 'charge_automatically', 'nmi_schedule', $5, $4, $6, $4)`,
		mid.UUID(), invID, custID, lastPaid, subID, nextBill)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("payments")+` (merchant_id, id, customer_id, channel, rail, psp_id, subscription_id, invoice_id, amount, currency, occurred_at, transaction_id)
		 VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, $6, 20000000, 'USD', $7, 'txn-mrr-1')`,
		mid.UUID(), uuid.New(), custID, pspID, subID, invID, lastPaid)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("psp_reads")+` (merchant_id, subscription_id, psp_id, reasons, due_at, attempts, last_read_at)
		 VALUES ($1, $2, $3, ARRAY['import'], $4, 0, $5)`,
		mid.UUID(), subID, pspID, now.Add(time.Hour), readAt)
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-HotHistoryWindow),
		})
	}))

	v := &Verifier{
		DB:    database,
		Clock: clockwork.NewFakeClockAt(now),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Builder: MerchantFetcherBuilder{
			Rails: rails.DefaultStatic(),
		},
	}
	v.init()

	settledCount, _, err := v.settleHotWindowSubscriptions(mctx, mid, pspID, now)
	require.NoError(t, err)
	require.Equal(t, 1, settledCount)

	var syncDayCount int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM `+tbl("mrr_movement_lines")+` WHERE merchant_id = $1 AND subscription_id = $2 AND occurred_at >= '2026-12-13T00:00:00Z'`,
		mid.UUID(), subID).Scan(&syncDayCount))
	require.Zero(t, syncDayCount, "reconcile hot-window settle must not stamp sync-day MRR movement lines")
}
