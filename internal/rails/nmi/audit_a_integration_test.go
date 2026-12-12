//go:build integration

package nmi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
)

// TestAuditAMandateHydrationAndMissedRebillReprobe verifies:
//  1. A1: Phase-2a recordNMIHistory populates billing.mandates for existing
//     imported NMI schedules when payment_method_id is present, AND Phase-2b
//     StepVaultHydration populates billing.mandates immediately once it links
//     payment_method_id onto a Phase-1-deferred NMI schedule whose payment was
//     already backfilled.
//  2. A7: When batch searchSchedules returns zero transactions due to
//     asymmetric NMI visibility lag (v5/subscriptions already advanced
//     next_billing_at before query.php indexed the renewal), settleNMICycles'
//     targeted confirmation re-probe recovers and settles the renewal instead
//     of falsely declaring missProviderSkipped / past_due.
type auditAMerchantConfig struct{}

func (auditAMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Audit A Shop", billing.MerchantSettings{}, nil
}
func (auditAMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (auditAMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (auditAMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (auditAMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (auditAMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

func TestAuditAMandateHydrationAndMissedRebillReprobe(t *testing.T) {
	ctx := t.Context()
	database, schema := testNMIPostgresWithRiver(t, "nmi_audita")
	database.SetMerchantConfig(auditAMerchantConfig{})

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(now)
	lc := subscriptions.NewSubscriptionLifecycleService(
		database,
		catalog.NewProductService(database),
		catalog.NewPriceService(database),
		entitlements.NewEntitlementService(database, clk),
		payments.NewPaymentService(database, clk),
		clk,
	)

	seedEnv := func(tag string) (billing.MerchantID, uuid.UUID, uuid.UUID, uuid.UUID) {
		mid := billing.MerchantID(uuid.New())
		pspID, prodID, priceID := uuid.New(), uuid.New(), uuid.New()
		_, err := database.DataPool().Exec(ctx,
			`INSERT INTO `+schema+`.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
			mid.UUID(), "audita-"+tag+"-"+uuid.NewString()[:8])
		require.NoError(t, err)
		mctx := merchant.WithID(ctx, mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
				ID: pspID, MerchantID: mid.UUID(), Key: "nmi-main", Rail: "nmi", Environment: "test", AccountID: "acct-" + tag,
			}); err != nil {
				return err
			}
			if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, read_at) VALUES ($1, $2, $3)`, mid.UUID(), pspID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
				 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly', $3, 'fixed', false, true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text), 10000000, 'USD', 720, 720, false, $5, $5)`,
				mid.UUID(), priceID, prodID, pspID, now)
			return err
		}))
		return mid, pspID, prodID, priceID
	}

	t.Run("A1_history_and_vault_hydration_populate_mandates", func(t *testing.T) {
		mid, pspID, prodID, priceID := seedEnv("a1")
		mctx := merchant.WithID(ctx, mid)
		start := now.Add(-20 * 24 * time.Hour).Truncate(24 * time.Hour)
		nextBill := start.Add(30 * 24 * time.Hour)

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
		vault1 := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1230"})
		vault2 := gateway.AddVault(nmimock.Card{Brand: "mastercard", Last4: "5555", Exp: "1130"})
		sched1 := gateway.AddSchedule(nmimock.Schedule{Vault: vault1, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
		sched2 := gateway.AddSchedule(nmimock.Schedule{Vault: vault2, Plan: "monthly", Amount: "10.00", Days: 30, Created: start, NextBilling: nextBill})
		sale1 := gateway.AddScheduleSale(sched1, start)
		sale2 := gateway.AddScheduleSale(sched2, start)

		cust1, pm1, sub1 := uuid.New(), uuid.New(), uuid.New()
		cust2, sub2 := uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			for _, c := range []struct {
				id    uuid.UUID
				vault string
			}{{cust1, vault1}, {cust2, vault2}} {
				if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c.id); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psp_customers (merchant_id, customer_id, psp_id, remote_customer_ref, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $5)`, mid.UUID(), c.id, pspID, c.vault, start); err != nil {
					return err
				}
			}
			// sub1 already has payment_method_id linked; Phase-2a history must create its mandate.
			if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: pm1, MerchantID: mid.UUID(), CustomerID: cust1, Rail: "nmi",
				RailCustomerRef: vault1, RailMethodRef: "1", PspID: &pspID, CreatedAt: start, UpdatedAt: start,
			}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, $8, 'active', 720, $9, $9, $10, $11)`,
				mid.UUID(), sub1, cust1, prodID, priceID, pm1, pspID, sched1, start, nextBill, now); err != nil {
				return err
			}
			// sub2 has NULL payment_method_id (Phase-1 deferred); Phase-2a backfills its payment,
			// then Phase-2b StepVaultHydration links its card and creates its mandate from billing.payments.
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
				 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'active', 720, $8, $8, $9, $10)`,
				mid.UUID(), sub2, cust2, prodID, priceID, pspID, sched2, start, nextBill, now); err != nil {
				return err
			}
			txdb := database.NewWithPgxTx(tx)
			for _, s := range []struct {
				id    uuid.UUID
				sched string
			}{{sub1, sched1}, {sub2, sched2}} {
				if err := observed.AcceptTerms(ctx, txdb, "nmi_subscription:"+s.sched, observed.Terms{
					SubscriptionID: s.id, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
					FromDue: nextBill, Hours: 720,
				}, now); err != nil {
					return err
				}
			}
			return nil
		}))

		client := newMockNMIClient(t, gateway)
		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			// Run Phase-2a history over [start - 1d, now).
			_, recErr, err := streamNMITransactions(ctx, database, lc, client, mid.UUID(), pspID, start.Add(-24*time.Hour), now, true, now)
			require.NoError(t, recErr)
			require.NoError(t, err)
			return nil
		}))

		// sub1 must already have its mandate from recordNMIHistory.
		var initTxn1 string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT COALESCE(initial_transaction_id, '') FROM `+schema+`.mandates WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
			mid.UUID(), sub1).Scan(&initTxn1))
		require.Equal(t, sale1.TransactionID, initTxn1, "recordNMIHistory must create mandate for existing linked NMI sub")

		// sub2 had NULL payment_method_id during Phase 2a, so mandate doesn't exist yet.
		var count2 int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.mandates WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
			mid.UUID(), sub2).Scan(&count2))
		require.Zero(t, count2)

		// Now run Phase-2b StepVaultHydration: links payment_method_id onto sub2 AND creates its mandate!
		res, err := StepVaultHydration(mctx, database, client, mid.UUID(), pspID, "", false, now)
		require.NoError(t, err)
		require.Equal(t, 1, res.SubscriptionsLinked)

		var initTxn2 string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT COALESCE(initial_transaction_id, '') FROM `+schema+`.mandates WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'`,
			mid.UUID(), sub2).Scan(&initTxn2))
		require.Equal(t, sale2.TransactionID, initTxn2, "StepVaultHydration must create mandate from billing.payments once card is linked")
	})

	t.Run("A7_confirmation_reprobe_settles_lagging_renewal_without_provider_skipped", func(t *testing.T) {
		mid, pspID, prodID, priceID := seedEnv("a7")
		mctx := merchant.WithID(ctx, mid)
		due := now.Add(-25 * time.Hour).Truncate(time.Hour)
		priorStart := due.Add(-30 * 24 * time.Hour)
		nextBill := due.Add(30 * 24 * time.Hour)

		gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return now }})
		gateway.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "10.00", Days: 30})
		vault := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242", Exp: "1230"})
		sched := gateway.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "10.00", Days: 30, Created: priorStart, NextBilling: nextBill})
		renewal := gateway.AddScheduleSale(sched, due)

		// Simulate asymmetric NMI visibility lag: first query.php call returns empty,
		// second (confirmation re-probe) returns the freshly-indexed renewal sale.
		var queryCalls atomic.Int32
		gateway.Intercept(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php")
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			if queryCalls.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/xml"}},
					Body:       io.NopCloser(strings.NewReader(`<?xml version="1.0" encoding="UTF-8"?><nm_response></nm_response>`)),
					Request:    r,
				}, nil
			}
			return serve(), nil
		})

		custID, pmID, subID := uuid.New(), uuid.New(), uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: pmID, MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
				RailCustomerRef: vault, RailMethodRef: "1", PspID: &pspID, CreatedAt: priorStart, UpdatedAt: priorStart,
			}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, payment_method_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, access_duration_hours_snapshot, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, 'nmi', 'nmi_schedule', true, $8, 'active', 720, $9, $9, $10, $11)`,
				mid.UUID(), subID, custID, prodID, priceID, pmID, pspID, sched, priorStart, due, now); err != nil {
				return err
			}
			return observed.AcceptTerms(ctx, database.NewWithPgxTx(tx), "nmi_subscription:"+sched, observed.Terms{
				SubscriptionID: subID, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: due, Hours: 720,
			}, now)
		}))

		client := newMockNMIClient(t, gateway)
		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
			require.NoError(t, err)
			snaps := map[uuid.UUID]*reconcile.RemoteSnapshot{
				subID: {
					Provider:  reconcile.ProviderNMI,
					FetchedAt: now,
					Subscriptions: []reconcile.RemoteSubscription{{
						RailSubscriptionID: sched,
						Status:             reconcile.SubscriptionStatusActive,
						NextBillingAt:      &nextBill,
					}},
				},
			}
			failed, err := settleNMICycles(ctx, database, lc, client, []*models.Subscription{sub}, snaps, now)
			require.NoError(t, err)
			require.Empty(t, failed)
			return nil
		}))

		var status string
		var periodEnd time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT status, current_period_ends_at FROM `+schema+`.subscriptions WHERE id = $1`, subID).Scan(&status, &periodEnd))
		require.Equal(t, "active", status, "lagging renewal recovered on confirmation re-probe must stay active")
		require.True(t, periodEnd.Equal(nextBill), "period must advance to nextBill=%v, got %v", nextBill, periodEnd)

		var missCount int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.subscription_changes WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'renewal_missed'`,
			mid.UUID(), subID).Scan(&missCount))
		require.Zero(t, missCount, "must not record renewal_missed when confirmation re-probe recovers the renewal")

		var payCount int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.payments WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = $3`,
			mid.UUID(), subID, renewal.TransactionID).Scan(&payCount))
		require.Equal(t, 1, payCount, "recovered renewal payment must be recorded")
		require.GreaterOrEqual(t, queryCalls.Load(), int32(2), "confirmation re-probe must have issued a second query.php read")
	})
}
