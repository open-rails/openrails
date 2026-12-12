//go:build integration

package nmi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestNMIHistorySkipRecordedPreservesInlineRefund(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	saleAt := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	refundAt := time.Date(2026, 11, 3, 14, 0, 0, 0, time.UTC)
	nextDue := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	database, schema, mid, pspID, prodID, priceID, custID := seedNMIWebhookFixture(t, "nmi_skip_ref", now)
	mctx := merchant.WithID(t.Context(), mid)
	subID := uuid.New()
	pmID := uuid.New()

	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
			RailCustomerRef: "vault_inline_1", RailMethodRef: "1", PspID: &pspID, CreatedAt: started, UpdatedAt: started,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, 'sched_inline_1', 'active', $8, $9, $10, $11, true)`,
			mid.UUID(), subID, custID, prodID, priceID, pmID, pspID, started, saleAt, nextDue, now); err != nil {
			return err
		}
		return observed.AcceptTerms(ctx, txdb, "nmi_subscription:sched_inline_1", observed.Terms{
			SubscriptionID: subID, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
			FromDue: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Hours: 720,
		}, now)
	}))

	clk := clockwork.NewFakeClockAt(now)
	lc := subscriptions.NewSubscriptionLifecycleService(
		database,
		catalog.NewProductService(database),
		catalog.NewPriceService(database),
		entitlements.NewEntitlementService(database, clk),
		payments.NewPaymentService(database, clk),
		clk,
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<nm_response></nm_response>`))
	}))
	t.Cleanup(srv.Close)
	client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), pspID, "gw-live", &billing.NMIPSP{
		SecurityKey: "sec_key",
		Environment: billing.EnvironmentTest,
	})
	require.NoError(t, err)
	client.LoopbackFixture = true
	client.QueryURL = srv.URL

	saleOnly := nmiint.QueryTransaction{
		TransactionID:   "txn_inline_1",
		SubscriptionID:  "sched_inline_1",
		CustomerVaultID: "vault_inline_1",
		Currency:        "USD",
		Condition:       "complete",
		Actions: []nmiint.QueryAction{{
			Amount:     "10.00",
			ActionType: "sale",
			Date:       saleAt.Format(nmiint.QueryTimeFormat),
			Success:    "1",
		}},
	}
	saleWithRefund := nmiint.QueryTransaction{
		TransactionID:   "txn_inline_1",
		SubscriptionID:  "sched_inline_1",
		CustomerVaultID: "vault_inline_1",
		Currency:        "USD",
		Condition:       "complete",
		Actions: []nmiint.QueryAction{
			{
				Amount:     "10.00",
				ActionType: "sale",
				Date:       saleAt.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			},
			{
				Amount:     "-10.00",
				ActionType: "refund",
				Date:       refundAt.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			},
		},
	}

	// Step 1: Sale is already recorded in billing.payments before StepHistory runs.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, []nmiint.QueryTransaction{saleOnly}, true, nil, now)
	}))

	// Step 2: StepHistory (skipRecorded=true) sees the same transaction_id carrying an inline refund.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, []nmiint.QueryTransaction{saleWithRefund}, true, nil, now)
	}))
	// Step 3: Replay with skipRecorded=true must remain idempotent.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, []nmiint.QueryTransaction{saleWithRefund}, true, nil, now)
	}))

	var saleCount, refundCount int
	var refundAmount int64
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = 'txn_inline_1' AND reversal_kind IS NULL`,
		mid.UUID(), subID).Scan(&saleCount))
	require.NoError(t, database.DataPool().QueryRow(t.Context(),
		`SELECT count(*), COALESCE(sum(amount), 0) FROM `+schema+`.payments WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = 'refund:txn_inline_1' AND reversal_kind = 'refund'`,
		mid.UUID(), subID).Scan(&refundCount, &refundAmount))
	require.Equal(t, 1, saleCount)
	require.Equal(t, 1, refundCount, "skipRecorded must not drop an unrecorded inline refund on an already-recorded transaction_id")
	require.Equal(t, int64(-10_000_000), refundAmount)
}

func TestNMIHistoryDay0AttributionOrderIndependent(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	jan1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	type paySnap struct {
		txnID          string
		attachedToSub  bool
		day0Attributed bool
		amount         int64
	}
	type outcome struct {
		startedAt           string
		payments            []paySnap
		openUnplacedItems   int
		attachedAttemptRows int
	}

	runOrder := func(oldestFirst bool) outcome {
		database, schema, mid, pspID, prodID, priceID, custID := seedNMIWebhookFixture(t, "nmi_day0_perm", now)
		mctx := merchant.WithID(t.Context(), mid)
		subID := uuid.New()
		pmID := uuid.New()

		// Subscription initially knows only Mar 1 as its start (2 cycles after Jan 1 Day-0 sale).
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := database.NewWithPgxTx(tx)
			q := txdb.Gen(ctx)
			if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
				return err
			}
			if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
				RailCustomerRef: "vault_day0", RailMethodRef: "1", PspID: &pspID, CreatedAt: jan1, UpdatedAt: jan1,
			}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, 'sched_day0', 'active', $8, $8, $9, $10, true)`,
				mid.UUID(), subID, custID, prodID, priceID, pmID, pspID, mar1, apr1, now); err != nil {
				return err
			}
			return observed.AcceptTerms(ctx, txdb, "nmi_subscription:sched_day0", observed.Terms{
				SubscriptionID: subID, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: apr1, Hours: 720,
			}, now)
		}))

		clk := clockwork.NewFakeClockAt(now)
		lc := subscriptions.NewSubscriptionLifecycleService(
			database,
			catalog.NewProductService(database),
			catalog.NewPriceService(database),
			entitlements.NewEntitlementService(database, clk),
			payments.NewPaymentService(database, clk),
			clk,
		)

		// Filtered report returns empty (Day-0 standalone sale is not tied to sched_day0 in NMI).
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<nm_response></nm_response>`))
		}))
		t.Cleanup(srv.Close)
		client, err := nmiint.NewAccountClient(slog.New(slog.DiscardHandler), mid.UUID(), pspID, "gw-live", &billing.NMIPSP{
			SecurityKey: "sec_key",
			Environment: billing.EnvironmentTest,
		})
		require.NoError(t, err)
		client.LoopbackFixture = true
		client.QueryURL = srv.URL

		t0 := nmiint.QueryTransaction{
			TransactionID:   "txn_day0_jan",
			CustomerVaultID: "vault_day0",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount:     "10.00",
				ActionType: "sale",
				Date:       jan1.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			}},
		}
		t1 := nmiint.QueryTransaction{
			TransactionID:   "txn_ren_feb",
			SubscriptionID:  "sched_day0",
			CustomerVaultID: "vault_day0",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount:     "10.00",
				ActionType: "sale",
				Date:       feb1.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			}},
		}
		t2 := nmiint.QueryTransaction{
			TransactionID:   "txn_ren_mar",
			SubscriptionID:  "sched_day0",
			CustomerVaultID: "vault_day0",
			Currency:        "USD",
			Condition:       "complete",
			Actions: []nmiint.QueryAction{{
				Amount:     "10.00",
				ActionType: "sale",
				Date:       mar1.Format(nmiint.QueryTimeFormat),
				Success:    "1",
			}},
		}

		chunks := [][]nmiint.QueryTransaction{{t2}, {t1}, {t0}}
		if oldestFirst {
			chunks = [][]nmiint.QueryTransaction{{t0}, {t1}, {t2}}
		}
		for _, chunk := range chunks {
			require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
				return recordNMIHistory(ctx, database, lc, client, mid.UUID(), pspID, chunk, true, nil, now)
			}))
		}

		var out outcome
		var gotStart time.Time
		require.NoError(t, database.DataPool().QueryRow(t.Context(),
			`SELECT started_at FROM `+schema+`.subscriptions WHERE id = $1`, subID).Scan(&gotStart))
		out.startedAt = gotStart.UTC().Format(time.RFC3339)

		rows, err := database.DataPool().Query(t.Context(),
			`SELECT transaction_id, subscription_id, amount, metadata
			 FROM `+schema+`.payments
			 WHERE merchant_id = $1 AND customer_id = $2
			 ORDER BY occurred_at ASC`,
			mid.UUID(), custID)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var txnID string
			var paySubID *uuid.UUID
			var amount int64
			var rawMeta []byte
			require.NoError(t, rows.Scan(&txnID, &paySubID, &amount, &rawMeta))
			meta := map[string]any{}
			if len(rawMeta) > 0 {
				_ = json.Unmarshal(rawMeta, &meta)
			}
			out.payments = append(out.payments, paySnap{
				txnID:          txnID,
				attachedToSub:  paySubID != nil && *paySubID == subID,
				day0Attributed: meta[nmiAttributionMetaKey] == nmiAttributionDay0Sale,
				amount:         amount,
			})
		}
		require.NoError(t, rows.Err())

		require.NoError(t, database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+schema+`.incident_items ii
			 JOIN `+schema+`.incidents i ON i.merchant_id = ii.merchant_id AND i.id = ii.incident_id
			 WHERE ii.merchant_id = $1 AND i.type = $2 AND i.subject = $3 AND ii.cleared_at IS NULL`,
			mid.UUID(), string(incidents.ProviderUnapplied), reconcile.HistoryUnplaced).Scan(&out.openUnplacedItems))
		require.NoError(t, database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+schema+`.payment_attempts
			 WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = 'txn_day0_jan'`,
			mid.UUID(), subID).Scan(&out.attachedAttemptRows))
		return out
	}

	newestToOldest := runOrder(false)
	oldestToNewest := runOrder(true)

	require.Equal(t, jan1.Format(time.RFC3339), newestToOldest.startedAt)
	require.Zero(t, newestToOldest.openUnplacedItems)
	require.Equal(t, []paySnap{
		{txnID: "txn_day0_jan", attachedToSub: true, day0Attributed: true, amount: 10_000_000},
		{txnID: "txn_ren_feb", attachedToSub: true, day0Attributed: false, amount: 10_000_000},
		{txnID: "txn_ren_mar", attachedToSub: true, day0Attributed: false, amount: 10_000_000},
	}, newestToOldest.payments)
	require.Equal(t, newestToOldest, oldestToNewest, "oldest-to-newest and newest-to-oldest NMI history sweeps must converge to identical Day-0 attribution")
}
