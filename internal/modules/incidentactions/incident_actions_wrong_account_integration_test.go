//go:build integration

package incidentactions_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/open-rails/openrails/internal/api"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/incidentactions"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

func testIncidentActionsPostgres(t *testing.T, prefix string) (*db.DB, string) {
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

type mapProber struct {
	mu      sync.Mutex
	answers map[string]struct {
		snap *reconcile.RemoteSnapshot
		err  error
	}
}

func (p *mapProber) ProbeSubscription(_ context.Context, subj reconcile.ProbeSubject) (*reconcile.RemoteSnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ans, ok := p.answers[subj.RailSubscriptionID]
	if !ok {
		return nil, reconcile.ErrWrongProviderAccount
	}
	return ans.snap, ans.err
}

type stubProberRail struct {
	prober reconcile.SubscriptionProber
}

func (r *stubProberRail) ID() models.Rail { return models.RailCCBill }
func (r *stubProberRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(models.RailCCBill)
	return d
}
func (r *stubProberRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ reconcile.ArmOptions) reconcile.ArmedRail {
	return reconcile.ArmedRail{Prober: r.prober}
}

func TestWrongAccountIncidentActionsEndAndSoftDelete(t *testing.T) {
	database, schema := testIncidentActionsPostgres(t, "incact_neg4")
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mid := billing.MerchantID(uuid.New())
	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "incact-neg4-"+mid.UUID().String()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "IncAct Neg4"}},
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

	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	merchSvc.WithRails(rails.DefaultStatic())
	cache.SetSync(merchSvc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)

	pspID := merchants.PspID("ccbill", "live", "945280")
	prober := &mapProber{answers: map[string]struct {
		snap *reconcile.RemoteSnapshot
		err  error
	}{}}
	builder := reconcile.MerchantFetcherBuilder{
		DB:        database,
		Merchants: merchSvc,
		Rails:     rails.NewRegistry(&stubProberRail{prober: prober}),
		Log:       logger,
	}

	entSvc := entitlements.NewEntitlementService(database, clockwork.NewFakeClockAt(now))
	actSvc := incidentactions.New(logger, incidentactions.Deps{
		DB:                 database,
		Clock:              clockwork.NewFakeClockAt(now),
		Config:             &billing.Config{},
		SubscriptionRepo:   subscriptions.NewSubscriptionRepo(database),
		EntitlementService: entSvc,
		PullClients:        func() reconcile.MerchantFetcherBuilder { return builder },
	})

	prodID := uuid.New()
	priceID := uuid.New()
	custEnd := uuid.New()
	custSoftDel := uuid.New()
	custPaid := uuid.New()
	custNowLive := uuid.New()
	subEnd := uuid.New()
	subSoftDel := uuid.New()
	subPaid := uuid.New()
	subNowLive := uuid.New()

	mctx := merchant.WithID(ctx, mid)
	var inc gen.BillingIncident
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		for _, cid := range []uuid.UUID{custEnd, custSoftDel, custPaid, custNowLive} {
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
		specs := []struct {
			id      uuid.UUID
			custID  uuid.UUID
			railSub string
			paid    bool
		}{
			{subEnd, custEnd, "ccbill-sub-end", true},
			{subSoftDel, custSoftDel, "ccbill-sub-softdel", false},
			{subPaid, custPaid, "ccbill-sub-paid", true},
			{subNowLive, custNowLive, "ccbill-sub-nowlive", false},
		}
		items := make([]incidents.Item, 0, len(specs))
		invNum := int64(2000)
		for _, s := range specs {
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions
				 (merchant_id, id, product_id, price_id, status, rail, collection_policy, card_subscription, rail_subscription_id, customer_id, psp_id, started_at, current_period_starts_at, current_period_ends_at)
				 VALUES ($1, $2, $3, $4, 'active', 'ccbill', 'provider', false, $5, $6, $7, $8, $8, $9)`,
				mid.UUID(), s.id, prodID, priceID, s.railSub, s.custID, pspID, now.Add(-30*24*time.Hour), now.Add(24*time.Hour)); err != nil {
				return err
			}
			// Seed imported book_history access tied to the subscription so we prove soft_delete_subscription prunes it,
			// while live subscription access is derived from billing.subscriptions.
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.product_access
				 (merchant_id, id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at)
				 VALUES ($1, $2, $3, $4, 'book_history', $5, $6, $7, $7)`,
				mid.UUID(), uuid.New(), s.custID, prodID, s.id.String(), now.Add(-30*24*time.Hour), now.Add(24*time.Hour)); err != nil {
				return err
			}
			if s.paid {
				invNum++
				invID := uuid.New()
				paidAt := now.Add(-30 * 24 * time.Hour)
				if _, err := tx.Exec(ctx,
					`INSERT INTO `+schema+`.invoices
					 (id, merchant_id, customer_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, completed_at, finalized_at)
					 VALUES ($1, $2, $3, 'merchant', 'paid', 'USD', 9990000, 9990000, $4, 'succeeded', 'send_invoice', 'provider', $5, $5)`,
					invID, mid.UUID(), s.custID, invNum, paidAt); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx,
					`INSERT INTO `+schema+`.payments
					 (merchant_id, id, customer_id, subscription_id, invoice_id, psp_id, rail, channel, transaction_id, amount, currency, occurred_at)
					 VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'rail', $7, 9990000, 'USD', $8)`,
					mid.UUID(), uuid.New(), s.custID, s.id, invID, pspID, "txn-"+s.railSub, paidAt); err != nil {
					return err
				}
			}
			// Offer soft_delete_subscription on subPaid too so we explicitly test the atomic payment-guard refusal!
			ev := map[string]any{
				"subscription_id":      billing.SubscriptionID(s.id).String(),
				"psp_id":               billing.PSPID(pspID).String(),
				"rail_subscription_id": s.railSub,
			}
			recommend.WrongAccountOffers(billing.SubscriptionID(s.id), billing.PSPID(pspID), s.railSub, true).Apply(ev)
			body, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			items = append(items, incidents.Item{Key: "subscription:" + s.id.String(), Body: body})
		}
		var rerr error
		inc, rerr = incidents.Raise(ctx, q, incidents.Incident{
			Merchant: mid.UUID(),
			PSP:      &pspID,
			Type:     incidents.DriftWrongAccount,
			Action:   "Wrong-account subscriptions need resolution.",
		}, items...)
		return rerr
	}))

	// Configure subNowLive as live at CCBill (simulating merchant adding subaccount 0001).
	prober.mu.Lock()
	prober.answers["ccbill-sub-nowlive"] = struct {
		snap *reconcile.RemoteSnapshot
		err  error
	}{
		snap: &reconcile.RemoteSnapshot{
			Provider:  reconcile.ProviderCCBill,
			FetchedAt: now,
			Subscriptions: []reconcile.RemoteSubscription{{
				RailSubscriptionID: "ccbill-sub-nowlive",
				Status:             reconcile.SubscriptionStatusActive,
			}},
		},
	}
	prober.mu.Unlock()

	// 1. Re-check safety: live schedule at provider refuses end_subscription with incident_facts_moved.
	_, err = actSvc.ActOnIncident(mctx, inc, mid.UUID(), incidents.ActionEndSubscription, billing.IncidentActionParams{
		Reason: "cleanup",
		Items:  []string{"subscription:" + subNowLive.String()},
	})
	var apiErr *api.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, billing.CodeIncidentFactsMoved, apiErr.Code)

	// 2. end_subscription on subEnd: ends as provider_ended, revokes stale access, clears item.
	resEnd, err := actSvc.ActOnIncident(mctx, inc, mid.UUID(), incidents.ActionEndSubscription, billing.IncidentActionParams{
		Reason: "confirmed legacy wrong-account sub",
		Items:  []string{"subscription:" + subEnd.String()},
	})
	require.NoError(t, err)
	require.Len(t, resEnd.Done, 1)
	require.Equal(t, billing.IncidentActionCompleted, resEnd.Done[0].Outcome)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var status string
		var endReason *string
		var readAt *time.Time
		require.NoError(t, database.Pool().QueryRow(ctx,
			`SELECT status, end_reason, provider_read_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subEnd).Scan(&status, &endReason, &readAt))
		require.Equal(t, string(models.StatusEnded), status)
		require.NotNil(t, endReason)
		require.Equal(t, string(models.EndReasonProviderEnded), *endReason)
		require.NotNil(t, readAt)

		liveAccess, err := entSvc.ListLiveAccessBySubscriptions(ctx, []uuid.UUID{subEnd}, now)
		require.NoError(t, err)
		require.Empty(t, liveAccess, "end_subscription must revoke live subscription access")
		return nil
	}))

	// 3. soft_delete_subscription on subPaid (has recorded payment): MUST REFUSE cleanly!
	_, err = actSvc.ActOnIncident(mctx, inc, mid.UUID(), incidents.ActionSoftDeleteSubscription, billing.IncidentActionParams{
		Reason: "try deleting paid sub",
		Items:  []string{"subscription:" + subPaid.String()},
	})
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, billing.CodeIncidentNotActionable, apiErr.Code)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var deletedAt *time.Time
		require.NoError(t, database.Pool().QueryRow(ctx,
			`SELECT deleted_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subPaid).Scan(&deletedAt))
		require.Nil(t, deletedAt, "paid subscription must never be soft-deleted")
		return nil
	}))

	// 4. soft_delete_subscription on subSoftDel (0 payments): succeeds, stamps deleted_at, revokes stale access, clears item.
	resSoftDel, err := actSvc.ActOnIncident(mctx, inc, mid.UUID(), incidents.ActionSoftDeleteSubscription, billing.IncidentActionParams{
		Reason: "zero-payment legacy import error",
		Items:  []string{"subscription:" + subSoftDel.String()},
	})
	require.NoError(t, err)
	require.Len(t, resSoftDel.Done, 1)
	require.Equal(t, billing.IncidentActionCompleted, resSoftDel.Done[0].Outcome)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var deletedAt *time.Time
		require.NoError(t, database.Pool().QueryRow(ctx,
			`SELECT deleted_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subSoftDel).Scan(&deletedAt))
		require.NotNil(t, deletedAt, "zero-payment subscription must be soft-deleted")

		var activeAccess int
		require.NoError(t, database.Pool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.product_access
			 WHERE merchant_id = $1 AND customer_id = $2 AND deleted_at IS NULL AND revoked_at IS NULL AND (ends_at IS NULL OR ends_at > $3)`,
			mid.UUID(), custSoftDel, now).Scan(&activeAccess))
		require.Equal(t, 0, activeAccess, "soft_delete_subscription must prune stale book_history access")

		liveAccess, err := entSvc.ListLiveAccessBySubscriptions(ctx, []uuid.UUID{subSoftDel}, now)
		require.NoError(t, err)
		require.Empty(t, liveAccess, "soft_delete_subscription must revoke live subscription access")
		return nil
	}))

	// 5. Resolving remaining items closes the incident cleanly!
	_, err = actSvc.ActOnIncident(mctx, inc, mid.UUID(), incidents.ActionEndSubscription, billing.IncidentActionParams{
		Reason: "end remaining paid wrong-account sub",
		Items:  []string{"subscription:" + subPaid.String()},
	})
	require.NoError(t, err)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		_, err := incidents.Clear(ctx, database.Gen(ctx), mid.UUID(), incidents.DriftWrongAccount, "subscription:"+subNowLive.String())
		require.NoError(t, err)
		got, err := database.Gen(ctx).GetIncident(ctx, gen.GetIncidentParams{
			ID:         inc.ID,
			MerchantID: func() *uuid.UUID { u := mid.UUID(); return &u }(),
		})
		require.NoError(t, err)
		require.Equal(t, incidents.StateResolved, got.State, "incident must resolve once all items are cleared")
		return nil
	}))
}
