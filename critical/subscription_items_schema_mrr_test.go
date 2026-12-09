//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
)

func TestSubscriptionItemsSchemaAndMRR(t *testing.T) {
	t.Run("primary-item-mirroring-views-and-invoice-lines", testPrimaryItemMirroringAndViews)
	t.Run("guard-triggers-and-live-engine-slot-sync", testSubscriptionItemGuardAndSlotSync)
	t.Run("multi-item-mrr-expansion-contraction-scheduled-and-unified-churn", testMultiItemMRRLifecycle)
	t.Run("mrr-queries-restate-price-refs-and-pending-change-constraints", testMultiItemMRRQueriesAndGuards)
	t.Run("metrics-by-psp-products-committed-loss-and-cross-date-scheduled", testMultiItemMetricsPSPCommittedAndScheduled)
}

func testPrimaryItemMirroringAndViews(t *testing.T) {
	a, _, sub := purchasedMembership(t)
	mid := a.alpha.MerchantID().UUID()

	// GetSubscription and ListSubscriptions both populate Subscription.Items with
	// the mirrored primary item at position 0.
	got, err := invoke[*billing.Subscription](t.Context(), a.alpha, "GetSubscription", sub.ID)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	require.True(t, got.Items[0].IsPrimary)
	require.Equal(t, 0, got.Items[0].Position)
	require.Equal(t, got.ProductID, got.Items[0].ProductID)
	require.NotNil(t, got.Items[0].PriceID)
	require.NotNil(t, got.PriceID)
	require.Equal(t, *got.PriceID, *got.Items[0].PriceID)
	require.NotNil(t, got.Items[0].Price)
	require.NotNil(t, got.Items[0].Product)
	require.False(t, got.Items[0].ID.IsZero())

	page, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{
		IDs: []billing.SubscriptionID{sub.ID},
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Len(t, page.Items[0].Items, 1)
	require.Equal(t, got.Items[0].ID, page.Items[0].Items[0].ID)

	// The invoice line that created the subscription carries SubscriptionItemID.
	invoicesPage, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{
		CustomerID: got.CustomerID,
	})
	require.NoError(t, err)
	var linked bool
	for _, inv := range invoicesPage.Items {
		for _, line := range inv.Lines {
			if line.SubscriptionID != nil && *line.SubscriptionID == sub.ID {
				require.NotNil(t, line.SubscriptionItemID)
				require.Equal(t, got.Items[0].ID, *line.SubscriptionItemID)
				linked = true
			}
		}
	}
	require.True(t, linked, "expected invoice line linked to primary subscription item")

	// Customer self-route also populates Items.
	status, raw := a.request(t, http.MethodGet, "/v1/me/subscriptions", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var mine billing.ListPage[billing.Subscription]
	require.NoError(t, json.Unmarshal(raw, &mine))
	require.NotEmpty(t, mine.Items)
	require.Len(t, mine.Items[0].Items, 1)
	require.Equal(t, got.Items[0].ID, mine.Items[0].Items[0].ID)

	// Verify DB row matches.
	var count int
	require.NoError(t, a.world.pool.QueryRow(t.Context(),
		"SELECT count(*) FROM "+pgx.Identifier{a.world.schema, "subscription_items"}.Sanitize()+" WHERE merchant_id = $1 AND subscription_id = $2 AND is_primary AND removed_at IS NULL",
		mid, sub.ID.UUID()).Scan(&count))
	require.Equal(t, 1, count)
}

func testSubscriptionItemGuardAndSlotSync(t *testing.T) {
	a, _, sub := purchasedMembership(t)
	w := a.world
	mid := a.alpha.MerchantID().UUID()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)

	addonPrice := mrrPlan(t, a.alpha, "addon-guard", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(15_000_000), BillingIntervalMonths: ptr(1)},
	})
	var addonProdID, addonPriceID uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(),
		"SELECT product_id, id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
		mid, addonPrice.String()).Scan(&addonProdID, &addonPriceID))

	// 1. Engine Stripe/NMI refuses rail_item_id on subscription_items (SQLSTATE 23514).
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		railItem := "si_bad_engine"
		_, err := gen.New(tx).CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: sub.ID.UUID(),
			CustomerID:     sub.CustomerID.UUID(),
			Position:       1,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			RailItemID:     &railItem,
			CreatedAt:      a.clock.Now(),
			UpdatedAt:      a.clock.Now(),
		})
		return err
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)

	// 2. Engine Stripe/NMI accepts add-on item and sets subscription_live_engine = true.
	var addonItemID uuid.UUID
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		item, err := gen.New(tx).CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: sub.ID.UUID(),
			CustomerID:     sub.CustomerID.UUID(),
			Position:       1,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			CreatedAt:      a.clock.Now(),
			UpdatedAt:      a.clock.Now(),
		})
		if err != nil {
			return err
		}
		addonItemID = item.ID
		require.True(t, item.SubscriptionLiveEngine)
		return nil
	}))

	// 3. Duplicate product on same customer across another live engine subscription
	// is refused by subscription_items_customer_live_product_key (23505).
	otherBasePrice := mrrPlan(t, a.alpha, "base-guard-2", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)},
	})
	var otherProdID, otherPriceID uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(),
		"SELECT product_id, id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
		mid, otherBasePrice.String()).Scan(&otherProdID, &otherPriceID))

	var secondSubID uuid.UUID
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		now := a.clock.Now()
		return tx.QueryRow(ctx,
			"INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, psp_id, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)"+
				" VALUES ($1, $2, $3, $4, 'active', $5, 'engine', true, $6, $7, $7, $8, $7, $7) RETURNING id",
			mid, sub.CustomerID.UUID(), otherProdID, otherPriceID, string(sub.Rail), sub.PSPID.UUID(), now, now.AddDate(0, 1, 0)).Scan(&secondSubID)
	}))

	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := gen.New(tx).CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: secondSubID,
			CustomerID:     sub.CustomerID.UUID(),
			Position:       1,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			CreatedAt:      a.clock.Now(),
			UpdatedAt:      a.clock.Now(),
		})
		return err
	})
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, "23505", pgErr.Code, "expected customer-scoped live product conflict")

	// 4. Canceling the first subscription propagates subscription_live_engine = false
	// via sync_subscription_items_live_engine, releasing the customer's product slot!
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		now := a.clock.Now()
		_, err := tx.Exec(ctx,
			"UPDATE billing.subscriptions SET status = 'ended', sub_status = 'merchant_cancel', cancel_type = 'merchant', canceled_at = $3, ended_at = $3, updated_at = $3 WHERE merchant_id = $1 AND id = $2",
			mid, sub.ID.UUID(), now)
		return err
	}))

	var liveFlag bool
	require.NoError(t, w.pool.QueryRow(t.Context(),
		"SELECT subscription_live_engine FROM "+pgx.Identifier{w.schema, "subscription_items"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
		mid, addonItemID).Scan(&liveFlag))
	require.False(t, liveFlag, "cancel must propagate subscription_live_engine = false to live items")

	// Now adding the same add-on product to secondSubID succeeds!
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		item, err := gen.New(tx).CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: secondSubID,
			CustomerID:     sub.CustomerID.UUID(),
			Position:       1,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			CreatedAt:      a.clock.Now(),
			UpdatedAt:      a.clock.Now(),
		})
		if err != nil {
			return err
		}
		require.True(t, item.SubscriptionLiveEngine)
		return nil
	}))
}

func testMultiItemMRRLifecycle(t *testing.T) {
	a, _ := newPaymentWorld(t)
	w := a.world
	mid := a.alpha.MerchantID().UUID()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)

	basePricePub := mrrPlan(t, a.alpha, "multi-base", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000), BillingIntervalMonths: ptr(1)},
	})
	addonPricePub := mrrPlan(t, a.alpha, "multi-addon", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1)},
	})

	priceIDs := func(pub billing.PriceID) (prod, price uuid.UUID) {
		require.NoError(t, w.pool.QueryRow(t.Context(),
			"SELECT product_id, id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
			mid, pub.String()).Scan(&prod, &price))
		return prod, price
	}
	baseProdID, basePriceID := priceIDs(basePricePub)
	addonProdID, addonPriceID := priceIDs(addonPricePub)

	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.NotEmpty(t, psps.Items)
	pspID := psps.Items[0].ID.UUID()
	rail := string(psps.Items[0].Rail)

	t0 := a.clock.Now().Truncate(time.Second)
	t1 := t0.Add(2 * time.Hour)
	t2 := t0.Add(4 * time.Hour)
	t3 := t0.Add(6 * time.Hour)
	t4 := t0.Add(8 * time.Hour)
	periodEnd := t0.AddDate(0, 1, 0)
	custID := uuid.New()

	// Step 1: Create customer & active engine subscription with base plan ($30/mo).
	var subID uuid.UUID
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)", mid, custID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			"INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, psp_id, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)"+
				" VALUES ($1, $2, $3, $4, 'active', $5, 'engine', true, $6, $7, $7, $8, $7, $7) RETURNING id",
			mid, custID, baseProdID, basePriceID, rail, pspID, t0, periodEnd).Scan(&subID); err != nil {
			return err
		}
		q := gen.New(tx)
		rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		return mrrhistory.Record(ctx, q, nil, &rows[0], mrrhistory.Who{})
	}))

	// Step 2 (t1): Add an add-on item ($10/mo x 2 seats = $20/mo) and record MRR.
	var addonItemID uuid.UUID
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		qty2 := int32(2)
		item, err := q.CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: subID,
			CustomerID:     custID,
			Position:       1,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			Quantity:       &qty2,
			CreatedAt:      t1,
			UpdatedAt:      t1,
		})
		if err != nil {
			return err
		}
		addonItemID = item.ID
		rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		return mrrhistory.RecordItems(ctx, q, &rows[0], t1, mrrhistory.Who{})
	}))

	// Verify aggregated MRR = $50/mo, per-product attribution = ($30 base, $20 addon),
	// and add-on expansion had logo_delta = 0 and subscriber_delta = 0!
	{
		rows := mrrDerived(t, w, mid, t1.Add(time.Minute), "SELECT level, mrr FROM mrr_now WHERE subscription_id = $2", subID)
		defer rows.Close()
		require.True(t, rows.Next())
		var lvl, mrr int64
		require.NoError(t, rows.Scan(&lvl, &mrr))
		require.Equal(t, int64(50_000_000), lvl)
		require.Equal(t, int64(50_000_000), mrr)
	}
	{
		rows := mrrDerived(t, w, mid, t1.Add(time.Minute),
			"SELECT product_id, mrr FROM mrr_now_items WHERE subscription_id = $2 ORDER BY product_id", subID)
		defer rows.Close()
		byProd := map[uuid.UUID]int64{}
		for rows.Next() {
			var pid uuid.UUID
			var m int64
			require.NoError(t, rows.Scan(&pid, &m))
			byProd[pid] = m
		}
		require.NoError(t, rows.Err())
		require.Equal(t, map[uuid.UUID]int64{baseProdID: 30_000_000, addonProdID: 20_000_000}, byProd)
	}
	{
		rows := mrrDerived(t, w, mid, t1.Add(time.Minute),
			"SELECT kind, delta, logo_delta, cause FROM mrr_mv WHERE customer_id = $2 ORDER BY occurred_at, id", custID)
		defer rows.Close()
		type mv struct {
			kind      string
			delta     int64
			logoDelta int
			cause     string
		}
		var got []mv
		for rows.Next() {
			var r mv
			require.NoError(t, rows.Scan(&r.kind, &r.delta, &r.logoDelta, &r.cause))
			got = append(got, r)
		}
		require.NoError(t, rows.Err())
		require.Equal(t, []mv{
			{kind: "new", delta: 30_000_000, logoDelta: 1, cause: "subscribed"},
			{kind: "expansion", delta: 20_000_000, logoDelta: 0, cause: "item_added"},
		}, got)
	}
	{
		rows := mrrDerived(t, w, mid, t1.Add(time.Minute),
			"SELECT COALESCE(sum(subscriber_delta), 0)::bigint FROM mrr_ln WHERE subscription_id = $2", subID)
		defer rows.Close()
		require.True(t, rows.Next())
		var subCount int64
		require.NoError(t, rows.Scan(&subCount))
		require.Equal(t, int64(1), subCount, "multi-item subscription must count as exactly 1 subscriber")
	}

	// Step 3 (t2): Schedule removal of the add-on at periodEnd -> MRRViews reports
	// scheduled contraction of -$20/mo at periodEnd!
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := gen.New(tx).SetSubscriptionItemPending(ctx, gen.SetSubscriptionItemPendingParams{
			MerchantID:         mid,
			SubscriptionID:     subID,
			ID:                 addonItemID,
			PendingRemove:      true,
			PendingEffectiveAt: &periodEnd,
			PendingAt:          &t2,
			UpdatedAt:          t2,
		})
		return err
	}))
	a.clock.advanceTo(t2.Add(time.Minute))
	mrrView := mrrOf(t, a.alpha, billing.SubscriptionID(subID))
	require.Equal(t, decUSD(50_000_000), mrrView.Amount)
	require.NotNil(t, mrrView.Scheduled)
	require.Equal(t, billing.ScheduledMRRContraction, mrrView.Scheduled.Kind)
	require.Equal(t, decUSD(-20_000_000), mrrView.Scheduled.Amount)
	require.True(t, mrrView.Scheduled.EffectiveAt.Equal(periodEnd))

	// Step 4 (t3): Remove the add-on item -> contraction of -$20/mo with logo_delta = 0.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RemoveSubscriptionItem(ctx, gen.RemoveSubscriptionItemParams{
			MerchantID:     mid,
			SubscriptionID: subID,
			ID:             addonItemID,
			Now:            t3,
		}); err != nil {
			return err
		}
		rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		return mrrhistory.RecordItems(ctx, q, &rows[0], t3, mrrhistory.Who{})
	}))

	// Re-add add-on (1 seat = $10/mo) at t3+30m so unified cancel churns both items together ($40/mo).
	t3b := t3.Add(30 * time.Minute)
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: subID,
			CustomerID:     custID,
			Position:       2,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			CreatedAt:      t3b,
			UpdatedAt:      t3b,
		}); err != nil {
			return err
		}
		rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		return mrrhistory.RecordItems(ctx, q, &rows[0], t3b, mrrhistory.Who{})
	}))

	// Step 5 (t4): Cancel the entire subscription immediately -> ONE unified churn movement
	// of -$40/mo with logo_delta = -1 and net subscriber_delta = 0!
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		old, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			"UPDATE billing.subscriptions SET status = 'ended', sub_status = 'user_cancel', cancel_type = 'user', canceled_at = $3, ended_at = $3, updated_at = $3 WHERE merchant_id = $1 AND id = $2",
			mid, subID, t4); err != nil {
			return err
		}
		written, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		return mrrhistory.Record(ctx, q, &old[0], &written[0], mrrhistory.Who{})
	}))

	{
		rows := mrrDerived(t, w, mid, t4.Add(time.Minute),
			"SELECT kind, delta, logo_delta, cause FROM mrr_mv WHERE customer_id = $2 ORDER BY occurred_at, id", custID)
		defer rows.Close()
		type mv struct {
			kind      string
			delta     int64
			logoDelta int
			cause     string
		}
		var got []mv
		for rows.Next() {
			var r mv
			require.NoError(t, rows.Scan(&r.kind, &r.delta, &r.logoDelta, &r.cause))
			got = append(got, r)
		}
		require.NoError(t, rows.Err())
		require.Equal(t, []mv{
			{kind: "new", delta: 30_000_000, logoDelta: 1, cause: "subscribed"},
			{kind: "expansion", delta: 20_000_000, logoDelta: 0, cause: "item_added"},
			{kind: "contraction", delta: -20_000_000, logoDelta: 0, cause: "item_removed"},
			{kind: "expansion", delta: 10_000_000, logoDelta: 0, cause: "item_added"},
			{kind: "churn", delta: -40_000_000, logoDelta: -1, cause: "canceled"},
		}, got)
	}
	{
		rows := mrrDerived(t, w, mid, t4.Add(time.Minute),
			"SELECT COALESCE(sum(subscriber_delta), 0)::bigint, COALESCE(sum(delta), 0)::bigint FROM mrr_ln WHERE subscription_id = $2", subID)
		defer rows.Close()
		require.True(t, rows.Next())
		var netSubs, netMRR int64
		require.NoError(t, rows.Scan(&netSubs, &netMRR))
		require.Equal(t, int64(0), netSubs, "net subscriber_delta after unified cancel must return to 0")
		require.Equal(t, int64(0), netMRR, "net MRR after unified cancel must return to 0")
	}
}

func testMultiItemMRRQueriesAndGuards(t *testing.T) {
	a, _ := newPaymentWorld(t)
	w := a.world
	mid := a.alpha.MerchantID().UUID()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)

	basePricePub := mrrPlan(t, a.alpha, "q-base", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000), BillingIntervalMonths: ptr(1)},
	})
	addonPricePub := mrrPlan(t, a.alpha, "q-addon", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)},
	})
	pendingPricePub := mrrPlan(t, a.alpha, "q-pending", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(25_000_000), BillingIntervalMonths: ptr(1)},
	})

	priceIDs := func(pub billing.PriceID) (prod, price uuid.UUID) {
		require.NoError(t, w.pool.QueryRow(t.Context(),
			"SELECT product_id, id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
			mid, pub.String()).Scan(&prod, &price))
		return prod, price
	}
	baseProdID, basePriceID := priceIDs(basePricePub)
	addonProdID, addonPriceID := priceIDs(addonPricePub)
	_, pendingPriceID := priceIDs(pendingPricePub)

	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.NotEmpty(t, psps.Items)
	pspID := psps.Items[0].ID.UUID()
	rail := string(psps.Items[0].Rail)

	t0 := a.clock.Now().Truncate(time.Second)
	t1 := t0.Add(time.Hour)
	periodEnd := t0.AddDate(0, 1, 0)
	custID := uuid.New()

	// Create an active engine subscription with base ($30) + add-on ($20) = $50/mo
	// on a live merchant and live PSP (FleetMRRByCurrency counts live books and live PSPs only).
	var livePSPID, subID, addonItemID uuid.UUID
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "UPDATE billing.merchants SET environment = 'live' WHERE id = $1", mid); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			"INSERT INTO billing.psps (merchant_id, key, rail, environment, account_id) VALUES ($1, 'stripe-live', $2, 'live', 'acct_live_fleet_mrr') RETURNING id",
			mid, rail).Scan(&livePSPID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)", mid, custID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			"INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, psp_id, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)"+
				" VALUES ($1, $2, $3, $4, 'active', $5, 'engine', true, $6, $7, $7, $8, $7, $7) RETURNING id",
			mid, custID, baseProdID, basePriceID, rail, livePSPID, t0, periodEnd).Scan(&subID); err != nil {
			return err
		}
		q := gen.New(tx)
		rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		if err := mrrhistory.Record(ctx, q, nil, &rows[0], mrrhistory.Who{}); err != nil {
			return err
		}
		item, err := q.CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: subID,
			CustomerID:     custID,
			Position:       1,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			CreatedAt:      t1,
			UpdatedAt:      t1,
		})
		if err != nil {
			return err
		}
		addonItemID = item.ID
		return mrrhistory.RecordItems(ctx, q, &rows[0], t1, mrrhistory.Who{})
	}))

	// B1: FleetMRRByCurrency & GetCheckoutCustomer aggregate all items.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		fleet, err := q.FleetMRRByCurrency(ctx, nil)
		require.NoError(t, err)
		require.Len(t, fleet, 1)
		require.Equal(t, "USD", fleet[0].Currency)
		require.Equal(t, int64(1), fleet[0].Subscriptions)
		require.Equal(t, int64(50_000_000), fleet[0].MonthlyAmount)

		chk, err := q.GetCheckoutCustomer(ctx, gen.GetCheckoutCustomerParams{
			MerchantID: mid,
			CustomerID: custID,
			At:         t1.Add(time.Minute),
			Money:      []string{"USD"},
		})
		require.NoError(t, err)
		require.True(t, chk.HadMrr)
		require.True(t, chk.HasMrr)
		return nil
	}))

	// B1 + H1: Provider Stripe multi-item subscription awaiting provider read:
	// ListPSPAwaiting sums all items ($30 + $20 = $50/mo), and Restate preserves
	// imported level rows on the non-primary add-on item.
	cust2 := uuid.New()
	var provSubID, provAddonID uuid.UUID
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)", mid, cust2); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			"INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, sync_status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)"+
				" VALUES ($1, $2, $3, $4, 'active', 'unverified', 'stripe', 'provider', false, 'sub_prov_multi_1', $5, $6, $6, $7, $6, $6) RETURNING id",
			mid, cust2, baseProdID, basePriceID, pspID, t0, periodEnd).Scan(&provSubID); err != nil {
			return err
		}
		q := gen.New(tx)
		rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{provSubID}})
		if err != nil {
			return err
		}
		if err := mrrhistory.Record(ctx, q, nil, &rows[0], mrrhistory.Who{}); err != nil {
			return err
		}
		railItem := "si_prov_addon_1"
		item, err := q.CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: provSubID,
			CustomerID:     cust2,
			Position:       1,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			RailItemID:     &railItem,
			CreatedAt:      t1,
			UpdatedAt:      t1,
		})
		if err != nil {
			return err
		}
		provAddonID = item.ID
		// Insert an imported level row for the add-on item so H1 verifies Restate does not wipe it.
		if _, err := tx.Exec(ctx,
			"INSERT INTO billing.mrr_log (merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id, currency, product_id, price_id, mrr_before, mrr, cause, imported, returned)"+
				" VALUES ($1, $2, $3, $4, 'level', $5, uuidv7(), 'USD', $6, $7, 0, 20000000, 'item_added', true, false)",
			mid, provSubID, provAddonID, cust2, t1, addonProdID, addonPriceID); err != nil {
			return err
		}

		awaiting, err := q.ListPSPAwaiting(ctx, gen.ListPSPAwaitingParams{MerchantID: mid, Now: t1.Add(time.Minute)})
		require.NoError(t, err)
		require.Len(t, awaiting, 1)
		require.Equal(t, int64(1), awaiting[0].Subscriptions)
		require.Equal(t, int64(50_000_000), awaiting[0].Mrr)

		// Restate the provider subscription: primary history restates cleanly while
		// the add-on item's imported level row remains intact.
		require.NoError(t, mrrhistory.Restate(ctx, q, mid, []uuid.UUID{provSubID}, t1.Add(time.Minute)))
		var addonRows int
		require.NoError(t, tx.QueryRow(ctx,
			"SELECT count(*) FROM billing.mrr_log WHERE merchant_id = $1 AND subscription_id = $2 AND subscription_item_id = $3 AND kind = 'level' AND imported",
			mid, provSubID, provAddonID).Scan(&addonRows))
		require.Equal(t, 1, addonRows, "Restate must not delete imported level rows of non-primary add-on items")
		return nil
	}))

	// H2: PricesHoldReferences catches add-on price & pending item price;
	// ProductTierGroupBlocked catches live engine item with pending_effective_at.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		refAddon, err := q.PricesHoldReferences(ctx, gen.PricesHoldReferencesParams{MerchantID: mid, PriceIds: []uuid.UUID{addonPriceID}})
		require.NoError(t, err)
		require.True(t, refAddon, "add-on item price must be held as referenced")

		refPendingBefore, err := q.PricesHoldReferences(ctx, gen.PricesHoldReferencesParams{MerchantID: mid, PriceIds: []uuid.UUID{pendingPriceID}})
		require.NoError(t, err)
		require.False(t, refPendingBefore)

		blockedBefore, err := q.ProductTierGroupBlocked(ctx, gen.ProductTierGroupBlockedParams{MerchantID: mid, ProductID: addonProdID})
		require.NoError(t, err)
		require.False(t, blockedBefore)

		_, err = q.SetSubscriptionItemPending(ctx, gen.SetSubscriptionItemPendingParams{
			MerchantID:         mid,
			SubscriptionID:     subID,
			ID:                 addonItemID,
			PendingPriceID:     &pendingPriceID,
			PendingRemove:      false,
			PendingEffectiveAt: &periodEnd,
			PendingAt:          &t1,
			UpdatedAt:          t1,
		})
		require.NoError(t, err)

		refPendingAfter, err := q.PricesHoldReferences(ctx, gen.PricesHoldReferencesParams{MerchantID: mid, PriceIds: []uuid.UUID{pendingPriceID}})
		require.NoError(t, err)
		require.True(t, refPendingAfter, "pending item price must be held as referenced")

		blockedAfter, err := q.ProductTierGroupBlocked(ctx, gen.ProductTierGroupBlockedParams{MerchantID: mid, ProductID: addonProdID})
		require.NoError(t, err)
		require.True(t, blockedAfter, "live engine item with pending change must block product tier-group move")
		return nil
	}))

	// M2: subscription_changes allows item-scoped pending_change with to_due_at != NULL
	// and to_price_id == NULL (scheduled item removal / seat-only change), while
	// still rejecting subscription-level (subscription_item_id IS NULL) without to_price_id.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			"INSERT INTO billing.subscription_changes (merchant_id, subscription_id, subscription_item_id, kind, occurred_at, decision, to_due_at)"+
				" VALUES ($1, $2, $3, 'pending_change', $4, 'scheduled', $5)",
			mid, subID, addonItemID, t1, periodEnd)
		return err
	}))
	err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			"INSERT INTO billing.subscription_changes (merchant_id, subscription_id, kind, occurred_at, decision, to_due_at)"+
				" VALUES ($1, $2, 'pending_change', $3, 'scheduled', $4)",
			mid, subID, t1, periodEnd)
		return err
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
}

func testMultiItemMetricsPSPCommittedAndScheduled(t *testing.T) {
	a, _ := newPaymentWorld(t)
	w := a.world
	mid := a.alpha.MerchantID().UUID()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)

	basePricePub := mrrPlan(t, a.alpha, "m-base", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000), BillingIntervalMonths: ptr(1)},
	})
	upgradePricePub := mrrPlan(t, a.alpha, "m-upgrade", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(45_000_000), BillingIntervalMonths: ptr(1)},
	})
	downgradePricePub := mrrPlan(t, a.alpha, "m-downgrade", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)},
	})
	addonPricePub := mrrPlan(t, a.alpha, "m-addon", billing.CreatePriceParams{
		Currency:        "USD",
		Kind:            "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalMonths: ptr(1)},
	})

	priceIDs := func(pub billing.PriceID) (prod, price uuid.UUID) {
		require.NoError(t, w.pool.QueryRow(t.Context(),
			"SELECT product_id, id FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+" WHERE merchant_id = $1 AND public_id = $2",
			mid, pub.String()).Scan(&prod, &price))
		return prod, price
	}
	baseProdID, basePriceID := priceIDs(basePricePub)
	_, upgradePriceID := priceIDs(upgradePricePub)
	_, downgradePriceID := priceIDs(downgradePricePub)
	addonProdID, addonPriceID := priceIDs(addonPricePub)

	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.NotEmpty(t, psps.Items)
	pspID := psps.Items[0].ID.UUID()
	pspDim := psps.Items[0].ID.String()
	rail := string(psps.Items[0].Rail)

	t0 := a.clock.Now().Truncate(time.Second)
	t1 := t0.Add(time.Hour)
	t2 := t0.Add(2 * time.Hour)
	t3 := t0.Add(3 * time.Hour)
	d1 := t0.AddDate(0, 1, 0)
	d2 := t0.AddDate(0, 1, 10)
	custID := uuid.New()

	// Seed active subscription: base $30/mo + add-on $20/mo = $50/mo on pspID.
	var subID, addonItemID uuid.UUID
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)", mid, custID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			"INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, rail, collection_policy, card_subscription, psp_id, started_at, current_period_starts_at, current_period_ends_at, created_at, updated_at)"+
				" VALUES ($1, $2, $3, $4, 'active', $5, 'engine', true, $6, $7, $7, $8, $7, $7) RETURNING id",
			mid, custID, baseProdID, basePriceID, rail, pspID, t0, d1).Scan(&subID); err != nil {
			return err
		}
		q := gen.New(tx)
		rows, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		if err := mrrhistory.Record(ctx, q, nil, &rows[0], mrrhistory.Who{}); err != nil {
			return err
		}
		item, err := q.CreateSubscriptionItem(ctx, gen.CreateSubscriptionItemParams{
			MerchantID:     mid,
			ID:             uuid.New(),
			SubscriptionID: subID,
			CustomerID:     custID,
			Position:       1,
			IsPrimary:      false,
			ProductID:      addonProdID,
			PriceID:        &addonPriceID,
			CreatedAt:      t1,
			UpdatedAt:      t1,
		})
		if err != nil {
			return err
		}
		addonItemID = item.ID
		return mrrhistory.RecordItems(ctx, q, &rows[0], t1, mrrhistory.Who{})
	}))

	// B3: Primary upgrade ($30 -> $45, while total MRR is $50) must yield 0 committed_loss,
	// and primary downgrade ($30 -> $20) must yield exactly $10 committed_loss (not $30).
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := gen.New(tx).SetPendingChange(ctx, gen.SetPendingChangeParams{
			MerchantID:     mid,
			SubscriptionID: subID,
			PriceID:        &upgradePriceID,
			EffectiveAt:    &d1,
			Now:            t2,
			Decision:       "scheduled",
		})
		return err
	}))
	a.clock.advanceTo(t2.Add(30 * time.Minute))
	// cmrr = mrr - committed_loss -> at $50 MRR with 0 committed_loss, cmrr == $50.
	require.EqualValues(t, int64(50_000_000), mrrThrough(t, a, "cmrr", a.clock.Now()),
		"primary upgrade on multi-item subscription must report 0 committed loss")

	// Clear upgrade, schedule primary downgrade ($30 -> $20 -> -$10 loss on primary only).
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetPendingChange(ctx, gen.SetPendingChangeParams{
			MerchantID:     mid,
			SubscriptionID: subID,
			Now:            t3,
			Decision:       "canceled",
		}); err != nil {
			return err
		}
		_, err := q.SetPendingChange(ctx, gen.SetPendingChangeParams{
			MerchantID:     mid,
			SubscriptionID: subID,
			PriceID:        &downgradePriceID,
			EffectiveAt:    &d1,
			Now:            t3.Add(time.Second),
			Decision:       "scheduled",
		})
		return err
	}))
	a.clock.advanceTo(t3.Add(30 * time.Minute))
	require.EqualValues(t, int64(40_000_000), mrrThrough(t, a, "cmrr", a.clock.Now()),
		"primary downgrade ($30->$20) on $50 multi-item subscription must subtract only $10 committed loss")

	// M1: Cross-date pending changes on the same subscription (primary +$15 on d1,
	// add-on removal -$20 on d2 != d1) must stay distinct in scheduled_mrr.
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		tCross := t3.Add(45 * time.Minute)
		if _, err := q.SetPendingChange(ctx, gen.SetPendingChangeParams{
			MerchantID:     mid,
			SubscriptionID: subID,
			Now:            tCross,
			Decision:       "canceled",
		}); err != nil {
			return err
		}
		if _, err := q.SetPendingChange(ctx, gen.SetPendingChangeParams{
			MerchantID:     mid,
			SubscriptionID: subID,
			PriceID:        &upgradePriceID,
			EffectiveAt:    &d1,
			Now:            tCross.Add(time.Second),
			Decision:       "scheduled",
		}); err != nil {
			return err
		}
		_, err := q.SetSubscriptionItemPending(ctx, gen.SetSubscriptionItemPendingParams{
			MerchantID:         mid,
			SubscriptionID:     subID,
			ID:                 addonItemID,
			PendingRemove:      true,
			PendingEffectiveAt: &d2,
			PendingAt:          &tCross,
			UpdatedAt:          tCross,
		})
		return err
	}))
	a.clock.advanceTo(t3.Add(time.Hour))
	sched := split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"scheduled_mrr"},
		By:       []string{"movement"},
		Range:    &billing.MetricsRange{From: a.clock.Now().Format(time.RFC3339), To: d2.Add(24 * time.Hour).Format(time.RFC3339)},
		Filters:  usdOnly,
	}), "movement", "scheduled_mrr")
	require.Equal(t, map[string]int64{"expansion": 15_000_000, "contraction": -20_000_000}, sched,
		"pending changes on distinct effective_at dates must not collapse across dates")

	// B2: Check MRR & subscribers by product_id before cancel, then cancel in the
	// next period and verify subscriber_churn_rate by ["psp"] AND by ["psp", "product_id"]
	// (which exercise compileMRR's subscribers_at_period_start AND compileMRRBase's
	// churned_subscribers with pspUnitLines) plus GRR/NRR!
	beforeWin := &billing.MetricsRange{From: t0.Add(-time.Hour).Format(time.RFC3339), To: a.clock.Now().Format(time.RFC3339)}
	byProdBefore := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"mrr", "subscribers"},
		By:       []string{"product_id"},
		Range:    beforeWin,
		Filters:  usdOnly,
	})
	gotBefore := map[string][2]int64{}
	for _, r := range byProdBefore {
		gotBefore[r["product_id"].(string)] = [2]int64{whole(t, r["mrr"]), whole(t, r["subscribers"])}
	}
	require.Equal(t, map[string][2]int64{
		billing.ProductID(baseProdID).String():  {30_000_000, 1},
		billing.ProductID(addonProdID).String(): {20_000_000, 1},
	}, gotBefore)

	// Advance into next period, cancel subscription immediately, and verify
	// subscriber_churn_rate by ["psp"] and by ["psp", "product_id"], plus GRR/NRR,
	// and verify a subsequent period has 0 remaining subscribers on BOTH products!
	periodStart := a.clock.Now().Add(24 * time.Hour)
	cancelAt := periodStart.Add(24 * time.Hour)
	a.clock.advanceTo(cancelAt)
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		old, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			"UPDATE billing.subscriptions SET status = 'ended', sub_status = 'user_cancel', cancel_type = 'user', canceled_at = $3, ended_at = $3, updated_at = $3 WHERE merchant_id = $1 AND id = $2",
			mid, subID, cancelAt); err != nil {
			return err
		}
		written, err := q.LockSubscriptionsForChange(ctx, gen.LockSubscriptionsForChangeParams{MerchantID: mid, Ids: []uuid.UUID{subID}})
		if err != nil {
			return err
		}
		return mrrhistory.Record(ctx, q, &old[0], &written[0], mrrhistory.Who{})
	}))
	a.clock.advanceTo(cancelAt.Add(48 * time.Hour))

	asFloat := func(v any) float64 {
		t.Helper()
		n, ok := v.(json.Number)
		require.True(t, ok, "expected json.Number, got %T (%v)", v, v)
		f, err := n.Float64()
		require.NoError(t, err)
		return f
	}

	churnWin := &billing.MetricsRange{From: periodStart.Format(time.RFC3339), To: cancelAt.Add(24 * time.Hour).Format(time.RFC3339)}
	churnByPSP := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"subscriber_churn_rate"},
		By:       []string{"psp"},
		Range:    churnWin,
		Filters:  usdOnly,
	})
	require.Len(t, churnByPSP, 1)
	require.Equal(t, pspDim, churnByPSP[0]["psp"])
	require.Equal(t, float64(1), asFloat(churnByPSP[0]["subscriber_churn_rate"]), "1 of 1 multi-item subscription on PSP churned")

	churnByPSPProd := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"subscriber_churn_rate"},
		By:       []string{"psp", "product_id"},
		Range:    churnWin,
		Filters:  usdOnly,
	})
	gotChurnProd := map[string]float64{}
	for _, r := range churnByPSPProd {
		require.Equal(t, pspDim, r["psp"])
		gotChurnProd[r["product_id"].(string)] = asFloat(r["subscriber_churn_rate"])
	}
	require.Equal(t, map[string]float64{
		billing.ProductID(baseProdID).String():  1,
		billing.ProductID(addonProdID).String(): 1,
	}, gotChurnProd, "both base and add-on products must show 100% churn (1 of 1) under by (psp, product_id)")

	// In the window strictly AFTER cancel, opening base by (psp, product_id) must be 0
	// (no +1 / -1 subscriber drift left behind on either product).
	postCancelWin := &billing.MetricsRange{From: cancelAt.Add(24 * time.Hour).Format(time.RFC3339), To: a.clock.Now().Format(time.RFC3339)}
	postPSPProd := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"subscriber_churn_rate"},
		By:       []string{"psp", "product_id"},
		Range:    postCancelWin,
		Filters:  usdOnly,
	})
	for _, r := range postPSPProd {
		require.Nil(t, r["subscriber_churn_rate"], "post-cancel base by (psp, product_id) must be empty/null (0 opening subscribers), got %v for %v", r["subscriber_churn_rate"], r["product_id"])
	}

	// Opening base retention (GRR/NRR) must drop the full $50 of $50 (0% retained, no item cap).
	retRows := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"grr", "nrr"},
		Range:    churnWin,
		Filters:  usdOnly,
	})
	require.Len(t, retRows, 1)
	require.Equal(t, float64(0), asFloat(retRows[0]["grr"]), "GRR must be 0 when entire $50 multi-item subscription churns")
	require.Equal(t, float64(0), asFloat(retRows[0]["nrr"]), "NRR must be 0 when entire $50 multi-item subscription churns")
}
