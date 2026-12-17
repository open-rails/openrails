//go:build integration

package nmi

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func TestStepHistoryBackdatesDiscoveryEndedSubscriptionsAndAmendsMRR(t *testing.T) {
	database, schema := testNMIPostgresWithRiver(t, "nmi_backdate_end")
	now := time.Date(2026, 12, 11, 1, 45, 25, 0, time.UTC)
	historyNow := now.Add(3 * time.Hour)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	_, err := database.DataPool().Exec(t.Context(),
		`INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "backdate-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "live", AccountID: "gw-live",
		}); err != nil {
			return err
		}
		if err := q.EnsurePSPVault(ctx, gen.EnsurePSPVaultParams{MerchantID: mid.UUID(), PspID: pspID}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, read_at) VALUES ($1, $2, $3)`,
			mid.UUID(), pspID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`,
			mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_30d', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 23000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID); err != nil {
			return err
		}
		return nil
	}))

	gateway := nmimock.NewUnstarted(nmimock.Options{Clock: func() time.Time { return historyNow }})
	vaultA := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	vaultB := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4243"})
	vaultC := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4244"})
	vaultD := gateway.AddVault(nmimock.Card{Brand: "visa", Last4: "4245"})

	seedCustomerAndSub := func(t *testing.T, schedID, vault string, startedAt time.Time, status string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		custID := uuid.New()
		subID := uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
				return err
			}
			if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
				ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custID, Rail: "nmi",
				RailCustomerRef: vault, RailMethodRef: gateway.Vault(vault).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at)
				 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, $7, $8, $9)`,
				mid.UUID(), subID, custID, prodID, priceID, pspID, schedID, status, startedAt); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot)
				 VALUES ($1, $2, $3, $4, 0, true, $5, $6, true)`,
				mid.UUID(), uuid.New(), subID, custID, prodID, priceID)
			return err
		}))
		return custID, subID
	}

	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))
	repo := subscriptions.NewSubscriptionRepo(database)

	// Sub A: legacy-imported NMI sub ended during roster catch-up as
	// provider_ended BEFORE its payment history was fetched (0 txns in snapshot).
	// Historical payments exist on 2026-06-30 and 2026-07-30 (30d cycle -> 2026-08-29).
	subAStart := time.Date(2025, 11, 2, 23, 59, 20, 0, time.UTC)
	subAPay1 := time.Date(2026, 6, 30, 10, 0, 0, 0, time.UTC)
	subAPay2 := time.Date(2026, 7, 30, 10, 0, 0, 0, time.UTC)
	subAWantEnd := subAPay2.Add(720 * time.Hour)
	custA, subAID := seedCustomerAndSub(t, "sched-absent-a", vaultA, subAStart, "active")

	// Sub B: provider_ended at discovery time whose latest payment (2026-11-29)
	// still covers past discovery time (2026-12-29 > 2026-12-11) -> must NOT move.
	subBStart := time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)
	subBPay := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	custB, subBID := seedCustomerAndSub(t, "sched-absent-b", vaultB, subBStart, "active")

	// End both A and B via ConvergeSubscriptionFromSnapshot with empty transactions
	// (simulating catch-up running before psp_history backfilled their charges).
	emptyAbsentSnap := &reconcile.RemoteSnapshot{
		Provider:     reconcile.ProviderNMI,
		FetchedAt:    now,
		Coverage:     reconcile.SnapshotCoverage{SubscriptionsExhaustive: true},
		Capabilities: reconcile.Capabilities{Subscriptions: true, Transactions: true},
	}
	for _, id := range []uuid.UUID{subAID, subBID} {
		sub, gerr := repo.GetByID(mctx, id)
		require.NoError(t, gerr)
		res, cerr := reconcile.ConvergeSubscriptionFromSnapshot(mctx, database.Log, database, lc, sub, emptyAbsentSnap, now, 7*24*time.Hour)
		require.NoError(t, cerr)
		require.True(t, res.Applied)
	}

	// Sub C: explicit user_cancel whose ended_at is far in the future and whose
	// canceled_at is AFTER its last paid period -> SettleEndedBookPeriod must keep
	// ended_at >= canceled_at and never move canceled_at.
	subCStart := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)
	subCPay := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	subCCanceledAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	subCBookEnd := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	custC := uuid.New()
	subCID := uuid.New()
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custC); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custC, Rail: "nmi",
			RailCustomerRef: vaultC, RailMethodRef: gateway.Vault(vaultC).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, canceled_at, ended_at, provider_read_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'sched-user-c', 'ended', 'user', $7, $8, $9, $10)`,
			mid.UUID(), subCID, custC, prodID, priceID, pspID, subCStart, subCCanceledAt, subCBookEnd, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, 0, true, $5, $6, true)`,
			mid.UUID(), uuid.New(), subCID, custC, prodID, priceID)
		return err
	}))

	// Sub D: unpaid_cutoff ended at discovery time before Phase 2b backfilled its
	// last payment from 7 months earlier (2026-05-15 -> paid through 2026-06-14).
	subDStart := time.Date(2025, 11, 15, 10, 0, 0, 0, time.UTC)
	subDPay := time.Date(2026, 5, 15, 10, 0, 0, 0, time.UTC)
	subDWantEnd := subDPay.Add(720 * time.Hour)
	custD := uuid.New()
	subDID := uuid.New()
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custD); err != nil {
			return err
		}
		if _, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID: uuid.New(), MerchantID: mid.UUID(), CustomerID: custD, Rail: "nmi",
			RailCustomerRef: vaultD, RailMethodRef: gateway.Vault(vaultD).BillingID, PspID: &pspID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, end_reason, started_at, canceled_at, ended_at, provider_read_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', false, 'sched-cutoff-d', 'ended', 'unpaid_cutoff', $7, $8, $8, $8, $8)`,
			mid.UUID(), subDID, custD, prodID, priceID, pspID, subDStart, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, 0, true, $5, $6, true)`,
			mid.UUID(), uuid.New(), subDID, custD, prodID, priceID)
		return err
	}))

	// Confirm A and B initially sit at discovery time now.
	for _, id := range []uuid.UUID{subAID, subBID} {
		row, gerr := database.Gen(mctx).GetSubscriptionByID(mctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: id})
		require.NoError(t, gerr)
		require.NotNil(t, row.EndedAt)
		require.True(t, row.EndedAt.UTC().Equal(now), "precondition: sub %s ended_at = %s", id, row.EndedAt.UTC())
		require.NotNil(t, row.CanceledAt)
		require.True(t, row.CanceledAt.UTC().Equal(now), "precondition: sub %s canceled_at = %s", id, row.CanceledAt.UTC())
	}

	// Populate mock NMI gateway with historical sales for A, B, C, and D.
	gateway.AddSchedule(nmimock.Schedule{ID: "sched-absent-a", Vault: vaultA, Plan: "monthly", Amount: "23.00", Days: 30, Created: subAStart, NextBilling: subAWantEnd})
	gateway.AddSchedule(nmimock.Schedule{ID: "sched-absent-b", Vault: vaultB, Plan: "monthly", Amount: "23.00", Days: 30, Created: subBStart, NextBilling: subBPay.Add(720 * time.Hour)})
	gateway.AddSchedule(nmimock.Schedule{ID: "sched-user-c", Vault: vaultC, Plan: "monthly", Amount: "23.00", Days: 30, Created: subCStart, NextBilling: subCPay.Add(720 * time.Hour)})
	gateway.AddSchedule(nmimock.Schedule{ID: "sched-cutoff-d", Vault: vaultD, Plan: "monthly", Amount: "23.00", Days: 30, Created: subDStart, NextBilling: subDWantEnd})
	gateway.AddScheduleSale("sched-absent-a", subAPay1)
	gateway.AddScheduleSale("sched-absent-a", subAPay2)
	gateway.AddScheduleSale("sched-absent-b", subBPay)
	gateway.AddScheduleSale("sched-user-c", subCPay)
	gateway.AddScheduleSale("sched-cutoff-d", subDPay)
	gateway.DeleteSchedule("sched-absent-a")
	gateway.DeleteSchedule("sched-absent-b")
	gateway.DeleteSchedule("sched-user-c")
	gateway.DeleteSchedule("sched-cutoff-d")

	client := newMockNMIClient(t, gateway)

	// Run StepHistory backwards from historyNow past subDPay (May 2026).
	for range 12 {
		cursor, started, merr := reconcile.HistoryMark(mctx, database.Gen(mctx), mid.UUID(), pspID, reconcile.HistoryCursor)
		require.NoError(t, merr)
		if started && cursor.Before(subDPay.Add(-7*24*time.Hour)) {
			break
		}
		wait, serr := StepHistory(mctx, database, lc, client, mid.UUID(), pspID, historyNow)
		require.NoError(t, serr)
		if wait == 0 {
			break
		}
	}

	// Verify Sub A: ended_at and canceled_at both backdated to subAWantEnd (2026-08-29),
	// NOT stuck at discovery time 2026-12-11, and NOT pulled earlier by the older 2026-06-30 charge.
	gotA, err := database.Gen(mctx).GetSubscriptionByID(mctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subAID})
	require.NoError(t, err)
	require.NotNil(t, gotA.EndedAt)
	require.True(t, gotA.EndedAt.UTC().Equal(subAWantEnd), "sub A ended_at: got %s want %s", gotA.EndedAt.UTC(), subAWantEnd)
	require.NotNil(t, gotA.CanceledAt)
	require.True(t, gotA.CanceledAt.UTC().Equal(subAWantEnd), "sub A canceled_at: got %s want %s", gotA.CanceledAt.UTC(), subAWantEnd)

	// Verify Sub A's subscription_changes has an amended cancel row with to_ended_at = subAWantEnd
	// preserving the original cancel end_reason, and mrr_movements reflects it immediately.
	var action string
	var decidedAt, endsAt time.Time
	var endReason *string
	err = database.DataPool().QueryRow(mctx,
		`SELECT cancel_action, to_canceled_at, to_ended_at, end_reason FROM `+schema+`.subscription_changes
		 WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'status' AND cancel_action IS NOT NULL
		 ORDER BY occurred_at DESC, id DESC LIMIT 1`,
		mid.UUID(), subAID).Scan(&action, &decidedAt, &endsAt, &endReason)
	require.NoError(t, err)
	require.Equal(t, "amended", action)
	require.True(t, endsAt.UTC().Equal(subAWantEnd), "subscription_changes amended to_ended_at: got %s want %s", endsAt.UTC(), subAWantEnd)
	require.True(t, decidedAt.UTC().Equal(subAWantEnd), "subscription_changes amended to_canceled_at: got %s want %s", decidedAt.UTC(), subAWantEnd)
	require.NotNil(t, endReason)
	require.Equal(t, "provider_ended", *endReason)

	// Verify derived MRR movements for custA churn at subAWantEnd (2026-08-29)
	// with ZERO movement on discovery day (2026-12-11).
	mvSQL, err := sqlschema.Rewrite(mrrhistory.WithProjection(
		`SELECT occurred_at, kind, delta FROM mrr_mv WHERE customer_id = $3 ORDER BY occurred_at, id`,
		"$1", "$2",
	), schema)
	require.NoError(t, err)
	rows, err := database.DataPool().Query(mctx, mvSQL, mid.UUID(), historyNow.Add(time.Hour), custA)
	require.NoError(t, err)
	defer rows.Close()
	type mv struct {
		at    time.Time
		kind  string
		delta int64
	}
	var mvs []mv
	for rows.Next() {
		var m mv
		require.NoError(t, rows.Scan(&m.at, &m.kind, &m.delta))
		mvs = append(mvs, m)
	}
	require.NoError(t, rows.Err())
	require.Len(t, mvs, 2, "expected new + churn movements for custA, got %+v", mvs)
	require.Equal(t, "new", mvs[0].kind)
	require.Equal(t, int64(23000000), mvs[0].delta)
	require.Equal(t, "churn", mvs[1].kind)
	require.Equal(t, int64(-23000000), mvs[1].delta)
	require.True(t, mvs[1].at.UTC().Equal(subAWantEnd), "custA churn must occur at %s, not discovery day; got %s", subAWantEnd, mvs[1].at.UTC())

	// Verify Sub B (active paid period past discovery time) stays at now.
	gotB, err := database.Gen(mctx).GetSubscriptionByID(mctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subBID})
	require.NoError(t, err)
	require.NotNil(t, gotB.EndedAt)
	require.True(t, gotB.EndedAt.UTC().Equal(now), "sub B ended_at must stay at %s, got %s", now, gotB.EndedAt.UTC())
	require.NotNil(t, gotB.CanceledAt)
	require.True(t, gotB.CanceledAt.UTC().Equal(now), "sub B canceled_at must stay at %s, got %s", now, gotB.CanceledAt.UTC())
	_ = custB

	// Verify Sub C (explicit user_cancel): ReprojectAndSync shortens ended_at
	// only to canceled_at (2026-11-01), never earlier than canceled_at.
	_, err = lc.ReprojectAndSync(mctx, database, subCID, historyNow, subscriptions.ReprojectOptions{
		SuppressEndedNotice:    true,
		SuppressCanceledNotice: true,
	})
	require.NoError(t, err)
	gotC, err := database.Gen(mctx).GetSubscriptionByID(mctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subCID})
	require.NoError(t, err)
	require.NotNil(t, gotC.EndedAt)
	require.True(t, gotC.EndedAt.UTC().Equal(subCCanceledAt), "explicit user_cancel ended_at must clamp at canceled_at %s, got %s", subCCanceledAt, gotC.EndedAt.UTC())
	require.NotNil(t, gotC.CanceledAt)
	require.True(t, gotC.CanceledAt.UTC().Equal(subCCanceledAt), "explicit user_cancel canceled_at must remain %s, got %s", subCCanceledAt, gotC.CanceledAt.UTC())

	// Verify Sub D (unpaid_cutoff): ended_at and canceled_at both backdated to subDWantEnd (2026-06-14).
	gotD, err := database.Gen(mctx).GetSubscriptionByID(mctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subDID})
	require.NoError(t, err)
	require.NotNil(t, gotD.EndedAt)
	require.True(t, gotD.EndedAt.UTC().Equal(subDWantEnd), "sub D unpaid_cutoff ended_at: got %s want %s", gotD.EndedAt.UTC(), subDWantEnd)
	require.NotNil(t, gotD.CanceledAt)
	require.True(t, gotD.CanceledAt.UTC().Equal(subDWantEnd), "sub D unpaid_cutoff canceled_at: got %s want %s", gotD.CanceledAt.UTC(), subDWantEnd)
}
