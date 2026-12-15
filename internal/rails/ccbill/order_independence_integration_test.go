//go:build integration

package ccbill

import (
	"context"
	"encoding/json"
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
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/disputes"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

type ccbillOrderEnv struct {
	database *db.DB
	schema   string
	mid      billing.MerchantID
	mctx     context.Context
	pspID    uuid.UUID
	prodID   uuid.UUID
	priceID  uuid.UUID
	custID   uuid.UUID
	now      time.Time
	logger   *slog.Logger
}

func setupCCBillOrderEnv(t *testing.T, prefix string, now time.Time) *ccbillOrderEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))

	mid := billing.MerchantID(uuid.New())
	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "CCBill Order Test"}},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	merchSvc.WithRails(rails.DefaultStatic())
	database.SetMerchantConfig(merchSvc)

	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()
	mctx := db.WithPSPID(merchant.WithID(ctx, mid), pspID)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		pool := database.DataPool()
		if _, err := pool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), prefix+"-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill-main', 'ccbill', 'live', '945280')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro-usd', 'Pro USD', 1, false, ARRAY['pro:usd'])`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, provider_owned, provider_psp_id, provider_snapshot, archived, revision, edits, amount, currency, billing_interval_hours, provider_access_default)
			VALUES ($1, $2, $3, 'usd-30d', 'price_cc_usd30', 'fixed', true, $4::uuid, jsonb_build_object('psp_id', $4::uuid::text), false, 1, 0, 23000000, 'USD', 720, true)`,
			mid.UUID(), priceID, prodID, pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO `+schema+`.price_psp_bindings (merchant_id, price_id, psp_id, rail, configuration, flex_id, recurring_billing_option_id)
			VALUES ($1, $2, $3, 'ccbill', '{}'::jsonb, 'flex_usd', 'opt_usd')`,
			mid.UUID(), priceID, pspID); err != nil {
			return err
		}
		_, err := pool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		return err
	}))

	return &ccbillOrderEnv{
		database: database, schema: schema, mid: mid, mctx: mctx,
		pspID: pspID, prodID: prodID, priceID: priceID, custID: custID,
		now: now, logger: logger,
	}
}

func (e *ccbillOrderEnv) webhookSvc(eventType CCBillWebhookEventType, payload any) *CCBillWebhookService {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	clk := clockwork.NewFakeClockAt(e.now)
	prodSvc := catalog.NewProductService(e.database)
	priceSvc := catalog.NewPriceService(e.database)
	entSvc := entitlements.NewEntitlementService(e.database, clk)
	paySvc := payments.NewPaymentService(e.database, clk)
	lc := subscriptions.NewSubscriptionLifecycleService(e.database, prodSvc, priceSvc, entSvc, paySvc, clk)
	return &CCBillWebhookService{
		Data: CCBillWebhookEvent{
			EventType: eventType,
			EventBody: raw,
		},
		DB:                           e.database,
		Clock:                        clk,
		ProductService:               prodSvc,
		PriceService:                 priceSvc,
		SubscriptionRepo:             subscriptions.NewSubscriptionRepo(e.database),
		SubscriptionLifecycleService: lc,
		PaymentService:               paySvc,
		Disputes:                     disputes.New(e.database, clk),
		Log:                          e.logger,
	}
}

func TestCCBillOrderPermutationCancelVsRenewal(t *testing.T) {
	t.Run("user_cancel_apr10_vs_renewal_apr15_converges_to_terminal_cancel_and_refund_review", func(t *testing.T) {
		started := time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC)
		prevEnd := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
		cancelAt := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
		renewalAt := time.Date(2026, 4, 15, 6, 0, 0, 0, time.UTC)
		nextEnd := time.Date(2026, 5, 15, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 4, 16, 12, 0, 0, 0, time.UTC)

		type outcome struct {
			terminalCancel   bool
			endReason        string
			canceledAt       string
			paymentRecorded  bool
			chargeAfterCount int
		}

		runOrder := func(renewalFirst bool) outcome {
			env := setupCCBillOrderEnv(t, "cc_perm_cr", now)
			subID := uuid.New()
			const railSub = "0123456789"
			require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx,
					`INSERT INTO `+env.schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, provider_access_default_snapshot)
					 VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, $7, 'active', $8, $8, $9, $10, true)`,
					env.mid.UUID(), subID, env.custID, env.prodID, env.priceID, env.pspID, railSub, started, prevEnd, now); err != nil {
					return err
				}
				return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "ccbill_seed:"+railSub, observed.Terms{
					SubscriptionID: subID, PriceID: env.priceID, Amount: 23_000_000, Currency: "USD",
					FromDue: prevEnd, Hours: 720,
				}, now)
			}))

			sendCancel := func() {
				svc := env.webhookSvc(EventTypeCancellation, CCBillCancellationEvent{
					SubscriptionID: railSub,
					Source:         "webAdmin",
					Reason:         "user",
					Timestamp:      cancelAt.Format(time.DateTime),
				})
				require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
					return svc.handleCancel(ctx)
				}))
			}
			sendRenewal := func() {
				svc := env.webhookSvc(EventTypeRenewalSuccess, CCBillRenewalSuccessEvent{
					SubscriptionID:     railSub,
					TransactionID:      "912233445500000901",
					BilledAmount:       "23.00",
					BilledCurrencyCode: "840",
					Timestamp:          renewalAt.Format(time.DateTime),
					RenewalDate:        prevEnd.Format(time.DateOnly),
					NextRenewalDate:    nextEnd.Format(time.DateOnly),
					CardType:           "VISA",
					Last4:              "1111",
				})
				require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
					return svc.handleRenewalSuccess(ctx)
				}))
			}

			if renewalFirst {
				sendRenewal()
				sendCancel()
			} else {
				sendCancel()
				sendRenewal()
			}

			var out outcome
			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				sub, err := subscriptions.NewSubscriptionRepo(env.database).GetByID(ctx, subID)
				if err != nil {
					return err
				}
				_, out.terminalCancel = subscriptions.TerminalCancelReason(sub)
				if sub.EndReason != nil {
					out.endReason = string(*sub.EndReason)
				}
				if sub.CanceledAt != nil {
					out.canceledAt = sub.CanceledAt.UTC().Format(time.RFC3339)
				}
				return nil
			}))
			var payCount int
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+env.schema+`.payments WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = '912233445500000901'`,
				env.mid.UUID(), subID).Scan(&payCount))
			out.paymentRecorded = payCount == 1
			require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
				`SELECT count(*) FROM `+env.schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND state = 'open'`,
				env.mid.UUID(), string(reconcile.FindingChargeAfterCancel)).Scan(&out.chargeAfterCount))
			return out
		}

		cancelFirst := runOrder(false)
		renewalFirst := runOrder(true)

		require.True(t, cancelFirst.terminalCancel)
		require.Equal(t, string(models.EndReasonUser), cancelFirst.endReason)
		require.Equal(t, cancelAt.Format(time.RFC3339), cancelFirst.canceledAt)
		require.True(t, cancelFirst.paymentRecorded)
		require.Equal(t, 1, cancelFirst.chargeAfterCount)
		require.Equal(t, cancelFirst, renewalFirst, "Renewal->Cancel and Cancel->Renewal must converge to identical terminal cancel + refund review state")
	})

	t.Run("earlier_renewal_apr1_after_later_cancel_apr15_never_revives_or_erases_cancel", func(t *testing.T) {
		started := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
		apr1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		apr15 := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
		may1 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 4, 16, 12, 0, 0, 0, time.UTC)

		env := setupCCBillOrderEnv(t, "cc_early_ren", now)
		subID := uuid.New()
		const railSub = "0987654321"
		require.NoError(t, env.database.MerchantTx(env.mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+env.schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, provider_read_at, provider_access_default_snapshot)
				 VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, $7, 'ended', 'unknown', $8, $8, $9, $10, $10, $11, true)`,
				env.mid.UUID(), subID, env.custID, env.prodID, env.priceID, env.pspID, railSub, started, apr1, apr15, now); err != nil {
				return err
			}
			return observed.AcceptTerms(ctx, env.database.NewWithPgxTx(tx), "ccbill_seed:"+railSub, observed.Terms{
				SubscriptionID: subID, PriceID: env.priceID, Amount: 23_000_000, Currency: "USD",
				FromDue: apr1, Hours: 720,
			}, now)
		}))

		svc := env.webhookSvc(EventTypeRenewalSuccess, CCBillRenewalSuccessEvent{
			SubscriptionID:     railSub,
			TransactionID:      "912233445500000902",
			BilledAmount:       "23.00",
			BilledCurrencyCode: "840",
			Timestamp:          apr1.Add(3 * time.Hour).Format(time.DateTime),
			RenewalDate:        apr1.Format(time.DateOnly),
			NextRenewalDate:    may1.Format(time.DateOnly),
			CardType:           "VISA",
			Last4:              "1111",
		})
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			return svc.handleRenewalSuccess(ctx)
		}))

		var status string
		var endReason *string
		var canceledAt, endedAt *time.Time
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT status, end_reason, canceled_at, ended_at FROM `+env.schema+`.subscriptions WHERE id = $1`,
			subID).Scan(&status, &endReason, &canceledAt, &endedAt))
		require.Equal(t, "ended", status, "earlier Apr 1 renewal must not revive subscription canceled on Apr 15")
		require.NotNil(t, endReason)
		require.Equal(t, "unknown", *endReason)
		require.NotNil(t, canceledAt)
		require.True(t, canceledAt.Equal(apr15))
		require.NotNil(t, endedAt)
		require.True(t, endedAt.Equal(apr15))

		var payCount, chargeAfterCount int
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.payments WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = '912233445500000902'`,
			env.mid.UUID(), subID).Scan(&payCount))
		require.Equal(t, 1, payCount, "earlier Apr 1 payment must still be recorded")
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT count(*) FROM `+env.schema+`.incidents WHERE merchant_id = $1 AND type = $2 AND state = 'open'`,
			env.mid.UUID(), string(reconcile.FindingChargeAfterCancel)).Scan(&chargeAfterCount))
		require.Zero(t, chargeAfterCount, "pre-cancel Apr 1 renewal must not raise charge-after-cancel")
	})
}

func TestCCBillOrderPermutationChargebackVsCancellationAndNew(t *testing.T) {
	now := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	signupAt := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	cancelAt := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	chargebackAt := time.Date(2026, 4, 20, 14, 0, 0, 0, time.UTC)
	endedAt := time.Date(2026, 4, 30, 23, 59, 59, 0, time.UTC)

	type paySnap struct {
		txnID        string
		amount       int64
		reversalKind string
	}
	type outcome struct {
		status            string
		dunningState      string
		endReason         string
		canceledAt        string
		startedAt         string
		priceMatched      bool
		hasPendingCBState bool
		payments          []paySnap
	}

	runOrder := func(newestFirst bool) outcome {
		env := setupCCBillOrderEnv(t, "cc_perm_cb", now)
		subID := uuid.New()
		const railSub = "0555666777"

		// Imported ended CCBill subscription with unknown price, unknown start, and unknown cancel reason.
		require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
			_, err := env.database.DataPool().Exec(ctx,
				`INSERT INTO `+env.schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, ended_at, provider_access_default_snapshot)
				 VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, $6, 'ended', 'unknown', $7, true)`,
				env.mid.UUID(), subID, env.custID, env.prodID, env.pspID, railSub, endedAt)
			return err
		}))

		newRow := ccbillint.DataLinkExportRow{
			TransactionType: ccbillint.DataLinkTxnNew,
			Fields: []string{
				"NEW", "945280", "0001", "555666777", signupAt.Format("2006-01-02 15:04:05"),
				"Ann", "Lee", "ann", "pw", "1 Main", "Town", "AZ", "85001", "US",
				"ann@example.com", "", "ACTIVE", "23.00", "30", "23.00", "30", "Y", "VISA", "", "",
			},
		}
		cancelRow := ccbillint.DataLinkExportRow{
			TransactionType: ccbillint.DataLinkTxnCancellation,
			Fields: []string{
				"CANCELLATION", "945280", "0001", "555666777",
				endedAt.Format("2006-01-02"), cancelAt.Format("2006-01-02"), "user",
			},
		}
		cbRow := ccbillint.DataLinkExportRow{
			TransactionType: ccbillint.DataLinkTxnChargeback,
			Fields: []string{
				"CHARGEBACK", "945280", "0001", "555666777",
				chargebackAt.Format("2006-01-02 15:04:05"), "23.00",
			},
		}

		// Deliver across separate daily ApplyHistory calls (simulating day-by-day DataLink sweeps).
		batches := [][]ccbillint.DataLinkExportRow{{newRow}, {cancelRow}, {cbRow}}
		if newestFirst {
			batches = [][]ccbillint.DataLinkExportRow{{cbRow}, {cancelRow}, {newRow}}
		}
		for _, batch := range batches {
			require.NoError(t, env.database.RunInMerchantConn(env.mctx, func(ctx context.Context) error {
				return ApplyHistory(ctx, env.database, env.mid.UUID(), env.pspID, batch, now)
			}))
		}

		var out outcome
		var dunningState, endReason *string
		var canceledAt, startedAt *time.Time
		var priceID *uuid.UUID
		var railState []byte
		require.NoError(t, env.database.DataPool().QueryRow(t.Context(),
			`SELECT s.status,
			        `+env.schema+`.derive_dunning_state(
			            s.status, s.collection_policy, dc.id IS NOT NULL,
			            dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
			        ),
			        s.end_reason, s.canceled_at, s.started_at, s.price_id, s.rail_state
			 FROM `+env.schema+`.subscriptions s
			 LEFT JOIN LATERAL (
			     SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			       FROM `+env.schema+`.invoices i
			      WHERE s.status = 'past_due'
			        AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			        AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
			        AND i.collection_owner = s.collection_policy
			        AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			      ORDER BY i.created_at, i.id LIMIT 1
			 ) dc ON true
			 WHERE s.id = $1`, subID).Scan(
			&out.status, &dunningState, &endReason, &canceledAt, &startedAt, &priceID, &railState))
		if dunningState != nil {
			out.dunningState = *dunningState
		}
		if endReason != nil {
			out.endReason = *endReason
		}
		if canceledAt != nil {
			out.canceledAt = canceledAt.UTC().Format(time.RFC3339)
		}
		if startedAt != nil {
			out.startedAt = startedAt.UTC().Format(time.RFC3339)
		}
		out.priceMatched = priceID != nil && *priceID == env.priceID
		if len(railState) > 0 {
			var state map[string]any
			if json.Unmarshal(railState, &state) == nil {
				_, out.hasPendingCBState = state[ccbillPendingChargebacksKey]
			}
		}

		rows, err := env.database.DataPool().Query(t.Context(),
			`SELECT transaction_id, amount, COALESCE(reversal_kind, '')
			 FROM `+env.schema+`.payments
			 WHERE merchant_id = $1 AND subscription_id = $2
			 ORDER BY occurred_at ASC, transaction_id ASC`,
			env.mid.UUID(), subID)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var p paySnap
			require.NoError(t, rows.Scan(&p.txnID, &p.amount, &p.reversalKind))
			out.payments = append(out.payments, p)
		}
		require.NoError(t, rows.Err())
		return out
	}

	orderA := runOrder(false) // NEW -> Cancellation -> Chargeback
	orderB := runOrder(true)  // Chargeback -> Cancellation -> NEW

	require.Equal(t, "ended", orderA.status)
	require.Empty(t, orderA.dunningState)
	require.Equal(t, "chargeback", orderA.endReason)
	require.Equal(t, chargebackAt.Format(time.RFC3339), orderA.canceledAt)
	require.Equal(t, signupAt.Format(time.RFC3339), orderA.startedAt)
	require.True(t, orderA.priceMatched)
	require.False(t, orderA.hasPendingCBState)
	require.Len(t, orderA.payments, 1, "anonymous chargeback evidence can establish the end reason without booking a reversal")
	require.Equal(t, orderA, orderB, "Chargeback->Cancellation->NEW and NEW->Cancellation->Chargeback must converge to identical canonical DB rows")
}
