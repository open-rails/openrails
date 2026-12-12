//go:build integration

package reconcile_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
	railccbill "github.com/open-rails/openrails/internal/rails/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

func testCCBillNeg4Postgres(t *testing.T, prefix string) (*db.DB, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))
	return database, schema
}

type stubCCBillPullRail struct {
	prober reconcile.SubscriptionProber
}

func (r *stubCCBillPullRail) ID() models.Rail { return models.RailCCBill }
func (r *stubCCBillPullRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(models.RailCCBill)
	return d
}
func (r *stubCCBillPullRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ reconcile.ArmOptions) reconcile.ArmedRail {
	return reconcile.ArmedRail{Prober: r.prober}
}

func TestCCBillWrongAccountUnblocksCatchUpAndAutoResolves(t *testing.T) {
	database, schema := testCCBillNeg4Postgres(t, "ccbill_neg4")
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mid := billing.MerchantID(uuid.New())
	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ccbill-neg4-"+mid.UUID().String()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "CCBill Neg4"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"ccbill": {
				Value: merchantdocs.PSP{
					Rail:        "ccbill",
					Environment: "live",
					AccountID:   "945280",
					Settings:    map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"},
					Secrets:     map[string]string{"salt.0000": "salt-0000", "datalink_username": "u", "datalink_password": "p"},
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)

	svc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	svc.WithRails(rails.DefaultStatic())
	cache.SetSync(svc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	pspID := merchants.PspID("ccbill", "live", "945280")

	var mu sync.Mutex
	responses := map[string]string{
		"0111111111000000001": "<?xml version='1.0'?><results><subscriptionStatus>2</subscriptionStatus><nextBillingDate>2027-01-12</nextBillingDate></results>",
		"0222222222000000002": "<?xml version='1.0'?><results>-4</results>",
		"0333333333000000003": "<?xml version='1.0'?><results>-4</results>",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		subID := r.PostForm.Get("subscriptionId")
		mu.Lock()
		body := responses[subID]
		mu.Unlock()
		if body == "" {
			body = "<results>-3</results>"
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)

	dlClient := ccbillint.NewDataLinkClient(logger, &billing.CCBillPSP{
		ClientAccnum:     "945280",
		Subaccounts:      []string{"0000"},
		DatalinkUsername: "neg4-integration-" + uuid.NewString()[:8],
		DatalinkPassword: "p",
	})
	dlClient.BaseURL = server.URL
	prober := &railccbill.SubscriptionProber{Client: dlClient, DB: database, MerchantID: mid.UUID()}

	verifier := &reconcile.Verifier{
		DB:    database,
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
		Builder: reconcile.MerchantFetcherBuilder{
			DB:        database,
			Merchants: svc,
			Rails:     rails.NewRegistry(&stubCCBillPullRail{prober: prober}),
			Log:       logger,
		},
	}

	custHealthy := uuid.New()
	custNeg4ZeroPay := uuid.New()
	custNeg4Paid := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	subHealthy := uuid.New()
	subNeg4ZeroPay := uuid.New()
	subNeg4Paid := uuid.New()
	staleAt := now.Add(-48 * time.Hour)
	oldPeriodEnd := now.Add(-72 * time.Hour)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		for _, cid := range []uuid.UUID{custHealthy, custNeg4ZeroPay, custNeg4Paid} {
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, currency, amount, billing_interval_months, archived, revision, edits)
			 VALUES ($1, $2, $3, 'pro-monthly', 'pr_pro_monthly', 'fixed', 'USD', 9990000, 1, false, 1, 0)`,
			mid.UUID(), priceID, prodID); err != nil {
			return err
		}
		for _, s := range []struct {
			id      uuid.UUID
			custID  uuid.UUID
			railSub string
		}{
			{subHealthy, custHealthy, "0111111111000000001"},
			{subNeg4ZeroPay, custNeg4ZeroPay, "0222222222000000002"},
			{subNeg4Paid, custNeg4Paid, "0333333333000000003"},
		} {
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions
				 (merchant_id, id, product_id, price_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id, current_period_ends_at)
				 VALUES ($1, $2, $3, $4, 'active', 'ccbill', 'provider', false, $5, $6, $7, $8)`,
				mid.UUID(), s.id, prodID, priceID, s.railSub, s.custID, pspID, oldPeriodEnd); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				 VALUES ($1, $2, $3, ARRAY['unverified'], $4)`,
				mid.UUID(), s.id, pspID, now.Add(-time.Minute)); err != nil {
				return err
			}
		}
		// Record a payment on subNeg4Paid so its incident item does not offer soft_delete_subscription.
		invID := uuid.New()
		paidAt := now.Add(-365 * 24 * time.Hour)
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices
			 (id, merchant_id, customer_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, completed_at, finalized_at)
			 VALUES ($1, $2, $3, 'merchant', 'paid', 'USD', 9990000, 9990000, 1001, 'succeeded', 'send_invoice', 'provider', $4, $4)`,
			invID, mid.UUID(), custNeg4Paid, paidAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.payments
			 (merchant_id, id, customer_id, subscription_id, invoice_id, psp_id, rail, channel, transaction_id, amount, currency, occurred_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'rail', 'ccbill-txn-paid-1', 9990000, 'USD', $7)`,
			mid.UUID(), uuid.New(), custNeg4Paid, subNeg4Paid, invID, pspID, paidAt); err != nil {
			return err
		}
		// Mark PSP stale so CatchUp must run and clear stale_since.
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET stale_since = EXCLUDED.stale_since, caught_up_at = NULL`,
			mid.UUID(), pspID, staleAt)
		return err
	}))

	// 1. Mixed batch (1 healthy + 2 wrong-account -4 subs): CatchUp must complete cleanly!
	require.NoError(t, verifier.CatchUp(ctx, mid, pspID))

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		// Stale episode cleared and caught_up_at set.
		var staleSince, caughtUpAt *time.Time
		require.NoError(t, database.Pool().QueryRow(ctx,
			`SELECT stale_since, caught_up_at FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
			mid.UUID(), pspID).Scan(&staleSince, &caughtUpAt))
		require.Nil(t, staleSince, "CCBill -4 must not keep PSP stale_since open")
		require.NotNil(t, caughtUpAt, "CCBill catch-up must set caught_up_at")

		// No rows left spinning in psp_reads.
		var queuedCount int
		require.NoError(t, database.Pool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND psp_id = $2`,
			mid.UUID(), pspID).Scan(&queuedCount))
		require.Equal(t, 0, queuedCount, "wrong-account subs must be removed from psp_reads instead of spinning")

		// Neither -4 sub was auto-canceled; both stamped provider_read_at.
		for _, id := range []uuid.UUID{subNeg4ZeroPay, subNeg4Paid} {
			var status string
			var readAt *time.Time
			require.NoError(t, database.Pool().QueryRow(ctx,
				`SELECT status, provider_read_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), id).Scan(&status, &readAt))
			require.Equal(t, string(models.StatusActive), status, "results=-4 must never auto-cancel subscription")
			require.NotNil(t, readAt, "wrong-account read must stamp provider_read_at")
		}

		// One drift.wrong_account incident opened for this PSP with 2 open items.
		inc, err := q.GetIncidentByIdentity(ctx, gen.GetIncidentByIdentityParams{
			Type:       incidents.DriftWrongAccount,
			Subject:    "",
			MerchantID: func() *uuid.UUID { u := mid.UUID(); return &u }(),
			PspID:      &pspID,
		})
		require.NoError(t, err)
		require.Equal(t, incidents.StateOpen, inc.State)

		items, err := q.ListIncidentItems(ctx, gen.ListIncidentItemsParams{IncidentID: inc.ID, RowLimit: 10})
		require.NoError(t, err)
		require.Len(t, items, 2)

		byKey := map[string]gen.BillingIncidentItem{}
		for _, it := range items {
			byKey[it.Key] = it
		}
		zeroPayItem := byKey["subscription:"+subNeg4ZeroPay.String()]
		paidItem := byKey["subscription:"+subNeg4Paid.String()]
		require.NotEmpty(t, zeroPayItem.Body)
		require.NotEmpty(t, paidItem.Body)

		var zeroEv, paidEv map[string]any
		require.NoError(t, json.Unmarshal(zeroPayItem.Body, &zeroEv))
		require.NoError(t, json.Unmarshal(paidItem.Body, &paidEv))

		zeroOffers, ok := recommend.FromEvidence(zeroEv)
		require.True(t, ok)
		require.Equal(t, recommend.ActionEndSubscription, zeroOffers.RecommendedAction)
		_, hasEnd := zeroOffers.Params(recommend.ActionEndSubscription)
		_, hasSoftDel := zeroOffers.Params(recommend.ActionSoftDeleteSubscription)
		require.True(t, hasEnd)
		require.True(t, hasSoftDel, "zero-payment wrong-account sub must offer soft_delete_subscription")

		paidOffers, ok := recommend.FromEvidence(paidEv)
		require.True(t, ok)
		require.Equal(t, recommend.ActionEndSubscription, paidOffers.RecommendedAction)
		_, hasEnd = paidOffers.Params(recommend.ActionEndSubscription)
		_, hasSoftDel = paidOffers.Params(recommend.ActionSoftDeleteSubscription)
		require.True(t, hasEnd)
		require.False(t, hasSoftDel, "wrong-account sub with payments must not offer soft_delete_subscription")
		return nil
	}))

	// 2. All-wrong-account catch-up batch (0 healthy subs in the batch) must ALSO complete catch-up!
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE `+schema+`.psp_sync_state SET stale_since = $3, caught_up_at = NULL, catch_up = NULL WHERE merchant_id = $1 AND psp_id = $2`,
			mid.UUID(), pspID, now.Add(-2*time.Hour))
		return err
	}))
	require.NoError(t, verifier.CatchUp(ctx, mid, pspID))
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var staleSince, caughtUpAt *time.Time
		require.NoError(t, database.Pool().QueryRow(ctx,
			`SELECT stale_since, caught_up_at FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
			mid.UUID(), pspID).Scan(&staleSince, &caughtUpAt))
		require.Nil(t, staleSince, "all-wrong-account catch-up batch must clear stale_since")
		require.NotNil(t, caughtUpAt, "all-wrong-account catch-up batch must set caught_up_at")
		return nil
	}))

	// 3. Auto-resolution: merchant adds the missing subaccount so CCBill now answers active for both subs.
	mu.Lock()
	responses["0222222222000000002"] = "<?xml version='1.0'?><results><subscriptionStatus>2</subscriptionStatus><nextBillingDate>2027-01-12</nextBillingDate></results>"
	responses["0333333333000000003"] = "<?xml version='1.0'?><results><subscriptionStatus>2</subscriptionStatus><nextBillingDate>2027-01-12</nextBillingDate></results>"
	mu.Unlock()

	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := database.NewWithPgxTx(tx).Gen(ctx).QueuePSPReads(ctx, gen.QueuePSPReadsParams{
			Reason:     reconcile.PSPReadRequested,
			DueAt:      now,
			MerchantID: mid.UUID(),
			Ids:        []uuid.UUID{subNeg4ZeroPay, subNeg4Paid},
		})
		return err
	}))
	_, err = verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		inc, err := database.Gen(ctx).GetIncidentByIdentity(ctx, gen.GetIncidentByIdentityParams{
			Type:       incidents.DriftWrongAccount,
			Subject:    "",
			MerchantID: func() *uuid.UUID { u := mid.UUID(); return &u }(),
			PspID:      &pspID,
		})
		require.NoError(t, err)
		require.Equal(t, incidents.StateResolved, inc.State, "drift.wrong_account must auto-resolve once re-reads succeed")
		return nil
	}))
}
