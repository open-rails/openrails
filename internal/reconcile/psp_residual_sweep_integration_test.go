//go:build integration

package reconcile

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

type stubResidualSweepRail struct {
	rails.StaticRail
	historySteps  atomic.Int32
	residualSteps atomic.Int32
	cursorTarget  func(step int32) (cursor, rows time.Time, wait time.Duration)
	sweepErr      error
	sweepFn       func(ctx context.Context, req ResidualSweepRequest) (ResidualSweepResult, error)
}

func (r *stubResidualSweepRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ ArmOptions) ArmedRail {
	return ArmedRail{Prober: stubNoopProber{}}
}

func (r *stubResidualSweepRail) StepHistory(ctx context.Context, req HistoryStepRequest) (time.Duration, error) {
	n := r.historySteps.Add(1)
	cur, rowsAt, wait := r.cursorTarget(n)
	if err := req.DB.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
		MerchantID: req.MerchantID, PspID: req.PSPID, EventDomain: HistoryCursor, WatermarkAt: cur,
	}); err != nil {
		return 0, err
	}
	if err := req.DB.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
		MerchantID: req.MerchantID, PspID: req.PSPID, EventDomain: HistoryRows, WatermarkAt: rowsAt,
	}); err != nil {
		return 0, err
	}
	return wait, nil
}

func (r *stubResidualSweepRail) StepResidualSweep(ctx context.Context, req ResidualSweepRequest) (ResidualSweepResult, error) {
	r.residualSteps.Add(1)
	if r.sweepErr != nil {
		return ResidualSweepResult{}, r.sweepErr
	}
	if r.sweepFn != nil {
		return r.sweepFn(ctx, req)
	}
	return ResidualSweepResult{Batches: 1, Probed: 3, SoftDeleted: 2}, nil
}

var (
	_ HistoryProvider       = (*stubResidualSweepRail)(nil)
	_ ResidualSweepProvider = (*stubResidualSweepRail)(nil)
)

func TestReadHistoryQueuesResidualSweepOnlyAfterPhase2bCompletionAndSkipsArchived(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_phase3_trigger")
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspActive := uuid.New()
	pspArchived := uuid.New()

	_, err := database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "p3trig-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspActive, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "test", AccountID: "acc-p3-live",
		}); err != nil {
			return err
		}
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspArchived, MerchantID: mid.UUID(), Key: "nmi-arch", Rail: "nmi", Environment: "test", AccountID: "acc-p3-arch",
		})
		return err
	}))

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	src := merchantdocs.NewFileSource()
	src.Put(mid, merchantdocs.Set{
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi-live": {Revision: 1, Value: merchantdocs.PSP{Rail: "nmi", Environment: "test", AccountID: "acc-p3-live", Archived: false}},
			"nmi-arch": {Revision: 1, Value: merchantdocs.PSP{Rail: "nmi", Environment: "test", AccountID: "acc-p3-arch", Archived: true}},
		},
	})
	cache := merchantdocs.NewCache(logger, src)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)

	hotCutoff := now.Add(-HotHistoryWindow)
	stub := &stubResidualSweepRail{
		StaticRail: rails.StaticRailFor(models.RailNMI),
		cursorTarget: func(step int32) (time.Time, time.Time, time.Duration) {
			switch step {
			case 1:
				// Phase 2a inside hot window: must NOT queue Phase 3.
				return now.Add(-20 * 24 * time.Hour), now, time.Second
			case 2:
				// Phase 2a boundary crossed, Phase 2b still pending (wait > 0): must NOT queue Phase 3.
				return hotCutoff, now, time.Second
			case 3:
				// Phase 2b reaches HistoryFloor (wait == 0), BEFORE Phase 1 roster mark exists: must NOT queue Phase 3.
				return HistoryFloor, HistoryFloor.Add(10 * 24 * time.Hour), 0
			default:
				// Phase 2b complete (wait == 0) WITH Phase 1 roster mark: MUST queue Phase 3 once.
				return HistoryFloor, HistoryFloor.Add(10 * 24 * time.Hour), 0
			}
		},
	}
	v := &Verifier{
		DB:    database,
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
		Builder: MerchantFetcherBuilder{
			Rails:     rails.NewRegistry(stub),
			Merchants: merchSvc,
			DB:        database,
			Log:       logger,
		},
	}
	v.init()

	countResidualJobs := func(psp uuid.UUID) int {
		t.Helper()
		var n int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.river_job WHERE kind = $1 AND args->>'psp_id' = $2`,
			KindPSPResidualSweep, psp.String()).Scan(&n))
		return n
	}

	// Step 1 (Phase 2a) -> 0 residual sweep jobs.
	_, err = v.ReadHistory(ctx, mid, pspActive)
	require.NoError(t, err)
	require.Equal(t, 0, countResidualJobs(pspActive))

	// Step 2 (Phase 2a boundary, wait > 0) -> 0 residual sweep jobs.
	_, err = v.ReadHistory(ctx, mid, pspActive)
	require.NoError(t, err)
	require.Equal(t, 0, countResidualJobs(pspActive))

	// Step 3 (Phase 2b at HistoryFloor, wait == 0, but NO Phase 1 roster mark) -> 0 residual sweep jobs!
	_, err = v.ReadHistory(ctx, mid, pspActive)
	require.NoError(t, err)
	require.Equal(t, 0, countResidualJobs(pspActive), "must not queue Phase 3 without Phase 1 roster completion mark")

	// Stamp Phase 1 roster mark cleanly.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return database.Gen(ctx).UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{
			MerchantID: mid.UUID(), PspID: pspActive, WatermarkAt: now,
		})
	}))

	// Step 4 -> Phase 2b complete + roster mark present -> queues Phase 3 ONCE and stamps ResidualSweepQueued!
	_, err = v.ReadHistory(ctx, mid, pspActive)
	require.NoError(t, err)
	require.Equal(t, 1, countResidualJobs(pspActive), "must queue Phase 3 once Phase 2b completes cleanly")
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		incomplete, err := jobargs.IncompleteResidualSweep(ctx, database.Gen(ctx), mid.UUID(), pspActive)
		require.NoError(t, err)
		require.True(t, incomplete, "queued residual sweep must be durably marked incomplete")
		return nil
	}))

	// Delete the River job and re-run ReadHistory -> durable mark prevents duplicate enqueue!
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job WHERE kind = $1`, KindPSPResidualSweep)
	require.NoError(t, err)
	_, err = v.ReadHistory(ctx, mid, pspActive)
	require.NoError(t, err)
	require.Equal(t, 0, countResidualJobs(pspActive), "durable state must prevent duplicate Phase 3 enqueue")

	// Advisory credentials refusal must NOT record failure or stale state on psp_sync_state!
	stub.sweepErr = rails.ErrKeyRefused
	_, _, err = v.StepResidualSweep(ctx, mid, pspActive, uuid.Nil, true)
	require.ErrorIs(t, err, rails.ErrKeyRefused)
	var syncFailure *string
	var syncFailedAt, syncStaleSince *time.Time
	var syncSweepState *string
	err = database.DataPool().QueryRow(ctx,
		`SELECT failure, failed_at, stale_since, residual_sweep_state FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
		mid.UUID(), pspActive).Scan(&syncFailure, &syncFailedAt, &syncStaleSince, &syncSweepState)
	require.NoError(t, err)
	require.Nil(t, syncFailure, "advisory mode must never record failure on psp_sync_state")
	require.Nil(t, syncFailedAt, "advisory mode must never record failed_at on psp_sync_state")
	require.Nil(t, syncStaleSince, "advisory mode must never open stale_since on psp_sync_state")
	require.NotNil(t, syncSweepState)
	require.Equal(t, jobargs.ResidualSweepQueued, *syncSweepState)
	stub.sweepErr = nil

	// Active PSP executes StepResidualSweep and advances durable state to ResidualSweepDone (2).
	res, wait, err := v.StepResidualSweep(ctx, mid, pspActive, uuid.Nil, false)
	require.NoError(t, err)
	require.Zero(t, wait)
	require.Equal(t, 2, res.SoftDeleted)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		incomplete, err := jobargs.IncompleteResidualSweep(ctx, database.Gen(ctx), mid.UUID(), pspActive)
		require.NoError(t, err)
		require.False(t, incomplete, "completed residual sweep must clear incomplete state")
		return nil
	}))

	// Archived PSP must execute ZERO provider calls and ZERO DB writes!
	prevSteps := stub.residualSteps.Load()
	archRes, archWait, err := v.StepResidualSweep(ctx, mid, pspArchived, uuid.Nil, false)
	require.NoError(t, err)
	require.Zero(t, archWait)
	require.Zero(t, archRes)
	require.Equal(t, prevSteps, stub.residualSteps.Load(), "archived PSP must never invoke StepResidualSweep")
}

func TestSixPointCertaintyGuardsAndMRRConsistency(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_6guards")
	ctx := t.Context()
	now := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	productID := uuid.New()
	priceID := uuid.New()
	importID := uuid.New()

	_, err := database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "guards-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "test", AccountID: "acc-6g",
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`,
			mid.UUID(), productID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO billing.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_months, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'pro-monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text), 20000000, 'USD', 1, true, $5, $5)`,
			mid.UUID(), priceID, productID, pspID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO billing.imports (id, merchant_id, kind, status, as_of, imported, updated, skipped, blocked)
			 VALUES ($1, $2, 'book', 'landed', $3, 1, 0, 0, 0)`,
			importID, mid.UUID(), now.Add(-48*time.Hour)); err != nil {
			return err
		}
		if err := q.UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: now,
		}); err != nil {
			return err
		}
		if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: HistoryFloor,
		}); err != nil {
			return err
		}
		return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryRows, WatermarkAt: HistoryFloor.Add(10 * 24 * time.Hour),
		})
	}))

	type subSpec struct {
		status              string
		startedAt           *time.Time
		endedAt             *time.Time
		currentPeriodEndsAt *time.Time
		providerReadAt      *time.Time
		legacyImport        bool
		importState         string
		withMRR             bool
	}
	started := now.Add(-365 * 24 * time.Hour)
	endedPast := now.Add(-180 * 24 * time.Hour)
	endedFuture := now.Add(30 * 24 * time.Hour)

	createSub := func(spec subSpec) (subID, custID uuid.UUID) {
		t.Helper()
		subID = uuid.New()
		custID = uuid.New()
		railID := "nmi-sub-" + subID.String()[:8]
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			txdb := database.NewWithPgxTx(tx)
			txq := txdb.Gen(ctx)
			if _, err := tx.Exec(ctx,
				`INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`,
				mid.UUID(), custID); err != nil {
				return err
			}
			var endReason *string
			if spec.status == "ended" {
				er := "unknown"
				endReason = &er
			}
			if _, err := subscriptionlog.Write(mrrhistory.ForRestate(ctx), txq, mid.UUID(), nil, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
				var row gen.BillingSubscription
				err := tx.QueryRow(ctx, `
					INSERT INTO billing.subscriptions (
						id, merchant_id, customer_id, product_id, price_id, psp_id, rail,
						collection_policy, card_subscription, rail_subscription_id, status,
						started_at, ended_at, current_period_ends_at, end_reason, provider_read_at, created_at, updated_at
					) VALUES ($1,$2,$3,$4,$5,$6,'nmi','nmi_schedule',true,$7,$8,$9,$10,$11,$12,$13,$14,$14)
					RETURNING *`,
					subID, mid.UUID(), custID, productID, priceID, pspID, railID,
					spec.status, spec.startedAt, spec.endedAt, spec.currentPeriodEndsAt, endReason, spec.providerReadAt, now.Add(-48*time.Hour),
				).Scan(
					&row.ID, &row.PriceID, &row.ProductID, &row.Status, &row.Rail, &row.CollectionPolicy,
					&row.CardSubscription, &row.RailSubscriptionID, &row.PaymentMethodID,
					&row.CurrentPeriodStartsAt, &row.CurrentPeriodEndsAt, &row.StartedAt, &row.EndedAt,
					&row.CanceledAt, &row.CreatedAt, &row.UpdatedAt,
					&row.TierGroup, &row.DeletionScheduledAt, &row.MerchantID, &row.CustomerID, &row.PspID,
					&row.DeletedAt, &row.RowVersion, &row.AccessDurationHoursSnapshot, &row.Quantity,
					&row.ProviderAccessDefaultSnapshot, &row.RailSubscriptionKey, &row.CheckoutSessionID,
					&row.ProviderReadAt, &row.TermsSource,
					&row.TermsPriceID, &row.TermsAmount, &row.TermsCurrency, &row.TermsCadenceHours,
					&row.TermsCadenceMonths, &row.TermsAnchorAt, &row.TermsDueAt, &row.RailState,
					&row.PendingFromPriceID, &row.PendingPriceID, &row.PendingQuantity,
					&row.PendingEffectiveAt, &row.PendingAt, &row.TierChangeReceipt, &row.CalendarAnchorAt,
					&row.CancelAtPeriodEnd, &row.DunningState, &row.EndReason,
				)
				if err != nil {
					return nil, err
				}
				return []gen.BillingSubscription{row}, nil
			}); err != nil {
				return err
			}
			if spec.legacyImport {
				impState := spec.importState
				if impState == "" {
					impState = "landed"
				}
				if _, err := tx.Exec(ctx,
					`INSERT INTO billing.import_records (merchant_id, import_id, kind, source_id, psp_id, provider_ref, customer_id, object_id, state)
					 VALUES ($1, $2, 'subscription', $3, $4, $5, $6, $7, $8)`,
					mid.UUID(), importID, "src-"+subID.String()[:8], pspID, railID, custID, subID, impState); err != nil {
					return err
				}
			}
			if spec.withMRR {
				if err := mrrhistory.Restate(ctx, txq, mid.UUID(), []uuid.UUID{subID}, now); err != nil {
					return err
				}
			}
			return nil
		}))
		return subID, custID
	}

	isDeleted := func(subID uuid.UUID) bool {
		t.Helper()
		var del *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT deleted_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subID).Scan(&del))
		return del != nil
	}

	baseParams := func(subID uuid.UUID) SoftDeleteBogusStubParams {
		return SoftDeleteBogusStubParams{
			MerchantID:        mid.UUID(),
			PSPID:             pspID,
			SubscriptionID:    subID,
			ConfirmedNotFound: true,
			ReadinessVerified: true,
			BreakerVerified:   true,
			PSPActive:         true,
			Advisory:          false,
			Now:               now,
		}
	}

	// Seed one matched imported live sub so the merchant has positive matches on this PSP.
	readAt := now.Add(-time.Hour)
	_, _ = createSub(subSpec{status: "active", startedAt: &started, providerReadAt: &readAt, legacyImport: true})

	t.Run("guard_1_rejects_non_imported_subscription", func(t *testing.T) {
		subID, _ := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: false})
		out, err := SoftDeleteBogusImportedStub(mctx, database, baseParams(subID))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard1NotImported, out.Guard)
		require.False(t, isDeleted(subID))
	})

	t.Run("guard_2_rejects_live_future_ended_or_provider_read_subscriptions", func(t *testing.T) {
		liveID, _ := createSub(subSpec{status: "active", startedAt: &started, legacyImport: true})
		out, err := SoftDeleteBogusImportedStub(mctx, database, baseParams(liveID))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard2NotCanceledPastEnded, out.Guard)
		require.False(t, isDeleted(liveID))

		futureID, _ := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedFuture, legacyImport: true})
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(futureID))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard2NotCanceledPastEnded, out.Guard)
		require.False(t, isDeleted(futureID))

		readID, _ := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, providerReadAt: &readAt, legacyImport: true})
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(readID))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard2NotCanceledPastEnded, out.Guard)
		require.False(t, isDeleted(readID))

		// H2: ended_at = NULL but current_period_ends_at is in the future -> refused!
		futurePeriodID, _ := createSub(subSpec{status: "ended", startedAt: &started, endedAt: nil, currentPeriodEndsAt: &endedFuture, legacyImport: true})
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(futurePeriodID))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard2NotCanceledPastEnded, out.Guard)
		require.False(t, isDeleted(futurePeriodID))
	})

	t.Run("guard_3_rejects_unconfirmed_404_or_incomplete_readiness", func(t *testing.T) {
		subID, _ := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true})

		p := baseParams(subID)
		p.ConfirmedNotFound = false
		out, err := SoftDeleteBogusImportedStub(mctx, database, p)
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard3NotDefinitiveAbsence, out.Guard)
		require.False(t, isDeleted(subID))

		p2 := baseParams(subID)
		p2.BreakerVerified = false
		out, err = SoftDeleteBogusImportedStub(mctx, database, p2)
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard3NotDefinitiveAbsence, out.Guard)
		require.False(t, isDeleted(subID))
	})

	t.Run("guard_4_rejects_any_money_or_billing_evidence", func(t *testing.T) {
		// 4a: Payment row exists
		subPay, custPay := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true})
		invID := uuid.New()
		payID := uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx,
				`INSERT INTO billing.invoices (id, merchant_id, customer_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, completed_at, finalized_at)
				 VALUES ($1, $2, $3, 'merchant', 'paid', 'USD', 2000, 2000, 1001, 'succeeded', 'send_invoice', 'provider', $4, $4)`,
				invID, mid.UUID(), custPay, endedPast.Add(-time.Hour)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO billing.payments (id, merchant_id, customer_id, channel, rail, psp_id, transaction_id, amount, currency, subscription_id, invoice_id, occurred_at)
				 VALUES ($1, $2, $3, 'rail', 'nmi', $4, $5, 2000, 'USD', $6, $7, $8)`,
				payID, mid.UUID(), custPay, pspID, "txn-"+subPay.String()[:8], subPay, invID, endedPast.Add(-time.Hour))
			return err
		}))
		out, err := SoftDeleteBogusImportedStub(mctx, database, baseParams(subPay))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard4HasBillingEvidence, out.Guard)
		require.False(t, isDeleted(subPay))

		// 4b: Invoice row referencing subscription exists
		subInv, custInv := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true})
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO billing.invoices (id, merchant_id, customer_id, subscription_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, period_starts_at, period_ends_at, due_at, voided_at, finalized_at)
				 VALUES ($1, $2, $3, $4, 'subscription', 'void', 'USD', 2000, 2000, 1002, 'requires_payment_method', 'charge_automatically', 'provider', $5, $6, $6, $6, $6)`,
				uuid.New(), mid.UUID(), custInv, subInv, started, endedPast)
			return err
		}))
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(subInv))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard4HasBillingEvidence, out.Guard)
		require.False(t, isDeleted(subInv))

		// 4c: Payment attempt referencing subscription exists
		subAtt, custAtt := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true})
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO billing.payment_attempts (id, merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, amount, currency, attempted_at, subscription_id, step, outcome)
				 VALUES ($1, $2, $3, $4, 'nmi', 'initial', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', 2000, 'USD', $5, $6, '1', 'approved')`,
				uuid.New(), mid.UUID(), custAtt, pspID, endedPast.Add(-time.Hour), subAtt)
			return err
		}))
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(subAtt))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard4HasBillingEvidence, out.Guard)
		require.False(t, isDeleted(subAtt))
	})

	t.Run("guard_5_rejects_active_or_open_product_access", func(t *testing.T) {
		// 5a: Future-ending product_access window
		subAcc, custAcc := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true})
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO billing.product_access (id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at)
				 VALUES ($1, $2, $3, $4, 'subscription', $5, $6, $7)`,
				uuid.New(), mid.UUID(), custAcc, productID, subAcc.String(), started, endedFuture)
			return err
		}))
		out, err := SoftDeleteBogusImportedStub(mctx, database, baseParams(subAcc))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard5HasActiveObligations, out.Guard)
		require.False(t, isDeleted(subAcc))

		// 5b: Open-ended (ends_at IS NULL) product_access window
		subOpen, custOpen := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true})
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO billing.product_access (id, merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at)
				 VALUES ($1, $2, $3, $4, 'grace', $5, $6, NULL)`,
				uuid.New(), mid.UUID(), custOpen, productID, subOpen.String(), started)
			return err
		}))
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(subOpen))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard5HasActiveObligations, out.Guard)
		require.False(t, isDeleted(subOpen))

		// 5c (M3): Active subscription_discounts row -> refused!
		subDisc, _ := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true})
		discID := uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx,
				`INSERT INTO billing.discounts (id, merchant_id, name, kind, percent_bps, duration, status)
				 VALUES ($1, $2, 'VIP20', 'percent', 2000, 'forever', 'active')`,
				discID, mid.UUID()); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO billing.subscription_discounts (id, merchant_id, subscription_id, discount_id, name, kind, percent_bps, duration, status)
				 VALUES ($1, $2, $3, $4, 'VIP20', 'percent', 2000, 'forever', 'active')`,
				uuid.New(), mid.UUID(), subDisc, discID)
			return err
		}))
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(subDisc))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard5HasActiveObligations, out.Guard)
		require.False(t, isDeleted(subDisc))
	})

	t.Run("guard_6_rejects_advisory_archived_readonly_or_disarmed_merchant", func(t *testing.T) {
		subID, _ := createSub(subSpec{status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true})

		// 6a: Advisory = true -> zero mutations, WouldDelete = true
		pAdv := baseParams(subID)
		pAdv.Advisory = true
		out, err := SoftDeleteBogusImportedStub(mctx, database, pAdv)
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.True(t, out.WouldDelete)
		require.Equal(t, ResidualGuard6NotArmedOrAdvisory, out.Guard)
		require.False(t, isDeleted(subID))

		// 6b: PSPActive = false (archived) -> refused
		pArch := baseParams(subID)
		pArch.PSPActive = false
		out, err = SoftDeleteBogusImportedStub(mctx, database, pArch)
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard6NotArmedOrAdvisory, out.Guard)
		require.False(t, isDeleted(subID))

		// 6c: Merchant writes='readonly' -> refused
		_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET writes = 'readonly' WHERE id = $1`, mid.UUID())
		require.NoError(t, err)
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(subID))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard6NotArmedOrAdvisory, out.Guard)
		require.False(t, isDeleted(subID))

		// 6d: Merchant writes='limited' with destructive_armed=true -> refused (M2)!
		_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET writes = 'limited', destructive_armed = true WHERE id = $1`, mid.UUID())
		require.NoError(t, err)
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(subID))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard6NotArmedOrAdvisory, out.Guard)
		require.False(t, isDeleted(subID))

		// 6e: Merchant writes='full' but destructive_armed=false -> refused
		_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET writes = 'full', destructive_armed = false WHERE id = $1`, mid.UUID())
		require.NoError(t, err)
		out, err = SoftDeleteBogusImportedStub(mctx, database, baseParams(subID))
		require.NoError(t, err)
		require.False(t, out.SoftDeleted)
		require.Equal(t, ResidualGuard6NotArmedOrAdvisory, out.Guard)
		require.False(t, isDeleted(subID))

		// Restore armed state for happy path!
		_, err = database.DataPool().Exec(ctx, `UPDATE billing.merchants SET writes = 'full', destructive_armed = true WHERE id = $1`, mid.UUID())
		require.NoError(t, err)
	})

	t.Run("happy_path_soft_deletes_bogus_stub_and_clears_imported_mrr_consistently", func(t *testing.T) {
		// M1: Seed with import_records.state='awaiting_read' to verify soft-delete
		// transitions it to 'read' so LiveProviderReadProgress.waiting drains cleanly!
		subID, custID := createSub(subSpec{
			status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true, importState: "awaiting_read", withMRR: true,
		})

		// Confirm pre-delete imported mrr_log level row exists!
		var beforeLevels int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.mrr_log WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'level'`,
			mid.UUID(), subID).Scan(&beforeLevels))
		require.Equal(t, 1, beforeLevels, "book-imported canceled stub should have 1 imported MRR level row before cleanup")

		// Clear any prior recompute queue entries from seeding so we prove
		// soft-delete itself enqueues Layer 2/3 recomputation!
		_, err = database.DataPool().Exec(ctx,
			`DELETE FROM `+schema+`.mrr_recompute_queue WHERE merchant_id = $1 AND customer_id = $2`,
			mid.UUID(), custID)
		require.NoError(t, err)

		out, err := SoftDeleteBogusImportedStub(mctx, database, baseParams(subID))
		require.NoError(t, err)
		require.True(t, out.SoftDeleted)
		require.Equal(t, ResidualGuardPassed, out.Guard)
		require.True(t, isDeleted(subID), "bogus stub must have deleted_at stamped")

		// M1: Verify import_records transitioned from awaiting_read -> read and waiting == 0!
		var impState string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT state FROM `+schema+`.import_records WHERE merchant_id = $1 AND object_id = $2`,
			mid.UUID(), subID).Scan(&impState))
		require.Equal(t, "read", impState, "soft-deleted bogus stub import_record must transition to read")
		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			prog, err := database.Gen(ctx).LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{
				MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID},
			})
			require.NoError(t, err)
			require.Len(t, prog, 1)
			require.Zero(t, prog[0].Waiting, "LiveProviderReadProgress.waiting must drain to 0 after soft-delete")
			return nil
		}))

		// Verify imported MRR level row was cleared and customer enqueued for Layer 2/3 recomputation!
		var afterLevels int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.mrr_log WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'level'`,
			mid.UUID(), subID).Scan(&afterLevels))
		require.Equal(t, 0, afterLevels, "soft-deleted bogus stub must have zero MRR level rows")

		var queued int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.mrr_recompute_queue WHERE merchant_id = $1 AND customer_id = $2`,
			mid.UUID(), custID).Scan(&queued))
		require.Equal(t, 1, queued, "customer must be enqueued in mrr_recompute_queue for Layer 2/3 recomputation")

		// Verify Layer 2 projection produces ZERO intervals and ZERO movements for the bogus stub!
		var logRows []mrrhistory.MRRLogRow
		require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			raw, err := database.Gen(ctx).ListCustomerMRRLogs(ctx, gen.ListCustomerMRRLogsParams{
				MerchantID: mid.UUID(), CustomerIds: []uuid.UUID{custID},
			})
			if err != nil {
				return err
			}
			for _, r := range raw {
				logRows = append(logRows, mrrhistory.MRRLogRow{
					ID:                 r.ID,
					SubscriptionID:     r.SubscriptionID,
					SubscriptionItemID: r.SubscriptionItemID,
					CustomerID:         r.CustomerID,
					Kind:               r.Kind,
					OccurredAt:         r.OccurredAt,
					ChangeID:           r.ChangeID,
					Currency:           r.Currency,
					ProductID:          r.ProductID,
					PriceID:            r.PriceID,
					MRRBefore:          r.MrrBefore,
					MRR:                r.Mrr,
					Cause:              r.Cause,
					Imported:           r.Imported,
					Returned:           r.Returned,
					Action:             r.Action,
					EndReason:          r.EndReason,
					DecidedAt:          r.DecidedAt,
					EndsAt:             r.EndsAt,
					RiskReason:         r.RiskReason,
				})
			}
			return nil
		}))
		proj := mrrhistory.ProjectCustomer(logRows, mrrhistory.CustomerMeta{})
		require.Empty(t, proj.MovementLines, "Layer 2 projection must have zero MRR movement lines for soft-deleted bogus stub")
		require.Empty(t, proj.Movements, "Layer 2 projection must have zero MRR movements for soft-deleted bogus stub")

		// Idempotency: re-running on already soft-deleted stub is a clean no-op!
		out2, err := SoftDeleteBogusImportedStub(mctx, database, baseParams(subID))
		require.NoError(t, err)
		require.False(t, out2.SoftDeleted)
		require.Equal(t, ResidualGuard2NotCanceledPastEnded, out2.Guard)
	})

	t.Run("wrong_key_incident_is_critical_and_hydrate_rejects_future_start", func(t *testing.T) {
		require.NoError(t, raiseWrongKeyIncident(mctx, database, mid.UUID(), pspID, ProviderNMI, gen.GetPSPImportedMatchStatsRow{
			TotalImported:         12,
			MatchedImported:       0,
			TotalLiveImported:     6,
			UnmatchedLiveImported: 6,
		}, "wrong-key circuit breaker tripped"))

		var severity string
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT severity FROM `+schema+`.incidents WHERE merchant_id = $1 AND psp_id = $2 AND subject = $3`,
			mid.UUID(), pspID, PSPWrongKeySuspected).Scan(&severity))
		require.Equal(t, "critical", severity, "psp_wrong_key_suspected must be raised at critical severity")

		// Future StartedAt (> now) must NEVER overwrite started_at.
		subFuture, _ := createSub(subSpec{
			status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true, importState: "awaiting_read",
		})
		futureStart := now.Add(48 * time.Hour)
		require.NoError(t, HydrateResidualSubscriptionFound(mctx, database, HydrateResidualFoundParams{
			MerchantID:     mid.UUID(),
			PSPID:          pspID,
			SubscriptionID: subFuture,
			StartedAt:      &futureStart,
			Now:            now,
		}))
		var gotFutureStart *time.Time
		var gotFutureReadAt *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT started_at, provider_read_at FROM `+schema+`.subscriptions WHERE id = $1`,
			subFuture).Scan(&gotFutureStart, &gotFutureReadAt))
		require.NotNil(t, gotFutureStart)
		require.True(t, gotFutureStart.Equal(started), "future started_at %s must not overwrite %s", gotFutureStart, started)
		require.NotNil(t, gotFutureReadAt)

		// Past StartedAt (<= now) recovers started_at normally.
		subPast, _ := createSub(subSpec{
			status: "ended", startedAt: &started, endedAt: &endedPast, legacyImport: true, importState: "awaiting_read",
		})
		earlierStart := started.Add(-7 * 24 * time.Hour)
		require.NoError(t, HydrateResidualSubscriptionFound(mctx, database, HydrateResidualFoundParams{
			MerchantID:     mid.UUID(),
			PSPID:          pspID,
			SubscriptionID: subPast,
			StartedAt:      &earlierStart,
			Now:            now,
		}))
		var gotPastStart *time.Time
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT started_at FROM `+schema+`.subscriptions WHERE id = $1`,
			subPast).Scan(&gotPastStart))
		require.NotNil(t, gotPastStart)
		require.True(t, gotPastStart.Equal(earlierStart), "past started_at must be recovered")
	})
}

var _ *db.DB // keep import explicit if needed
