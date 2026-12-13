//go:build integration

package reconcile

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
)

type noopRailFetcher struct{}

func (noopRailFetcher) Name() string               { return string(ProviderNMI) }
func (noopRailFetcher) Capabilities() Capabilities { return Capabilities{} }
func (noopRailFetcher) Fetch(_ context.Context, _ FetchParams) (*RemoteSnapshot, error) {
	return &RemoteSnapshot{Provider: ProviderNMI}, nil
}

type unblockTestRail struct {
	reader        *unblockTestReader
	lastBootstrap atomic.Bool
	historyErr    error
}

func (r *unblockTestRail) ID() models.Rail { return models.RailNMI }
func (r *unblockTestRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(models.RailNMI)
	return d
}
func (r *unblockTestRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ ArmOptions) ArmedRail {
	return ArmedRail{Fetcher: noopRailFetcher{}}
}
func (r *unblockTestRail) NewPSPReader(req ReaderRequest) PSPReader {
	r.lastBootstrap.Store(req.Bootstrap)
	return r.reader
}
func (r *unblockTestRail) StepHistory(_ context.Context, _ HistoryStepRequest) (time.Duration, error) {
	return 0, r.historyErr
}

var (
	_ FetcherProvider = (*unblockTestRail)(nil)
	_ ReaderProvider  = (*unblockTestRail)(nil)
	_ HistoryProvider = (*unblockTestRail)(nil)
)

type unblockTestReader struct {
	now             time.Time
	streamOnce      atomic.Bool
	liveKeys        []string
	tombstoneLive   bool
	readCalls       atomic.Int32
	verifyCalls     atomic.Int32
	walkRosterCalls atomic.Int32
}

func (r *unblockTestReader) Batch() int { return 50 }

func (r *unblockTestReader) StreamBootstrap(_ context.Context, opts StreamingBootstrapOptions, onPage func(railKeys []string, pageReader PSPReader) error) (StreamingBootstrapResult, error) {
	if !r.streamOnce.CompareAndSwap(false, true) {
		return StreamingBootstrapResult{}, nil
	}
	if err := onPage(r.liveKeys, &unblockDeferredPageReader{now: r.now}); err != nil {
		return StreamingBootstrapResult{}, err
	}
	return StreamingBootstrapResult{
		Handled:              true,
		RosterWalked:         true,
		DeferredTransactions: opts.DeferTransactions,
	}, nil
}

func (r *unblockTestReader) Read(_ context.Context, subs []*models.Subscription, now time.Time) map[uuid.UUID]*PSPRead {
	r.readCalls.Add(int32(len(subs)))
	out := make(map[uuid.UUID]*PSPRead, len(subs))
	for _, s := range subs {
		if r.tombstoneLive && s.Status != models.StatusEnded {
			out[s.ID] = &PSPRead{
				Terms: &RemoteSubscription{
					RailSubscriptionID: s.RailSubscriptionID,
					Status:             SubscriptionStatusExpired,
				},
				Snapshot: &RemoteSnapshot{
					Provider:     ProviderNMI,
					FetchedAt:    now,
					Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
					Capabilities: Capabilities{Subscriptions: true, Transactions: true},
				},
			}
			continue
		}
		out[s.ID] = &PSPRead{
			Unheld:   true,
			Snapshot: &RemoteSnapshot{Provider: ProviderNMI, FetchedAt: now},
		}
	}
	return out
}

func (r *unblockTestReader) Verify(_ context.Context, subs []*models.Subscription, now time.Time) (map[uuid.UUID]*PSPRead, error) {
	r.verifyCalls.Add(int32(len(subs)))
	out := make(map[uuid.UUID]*PSPRead, len(subs))
	for _, s := range subs {
		out[s.ID] = &PSPRead{
			Snapshot: &RemoteSnapshot{Provider: ProviderNMI, FetchedAt: now},
		}
	}
	return out, nil
}

func (r *unblockTestReader) ChargeSchedules(_ context.Context, _ []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func (r *unblockTestReader) WalkRoster(_ context.Context, _ uuid.UUID, _ time.Time) ([]uuid.UUID, []string, error) {
	r.walkRosterCalls.Add(1)
	return nil, nil, nil
}

type unblockDeferredPageReader struct {
	now time.Time
}

func (r *unblockDeferredPageReader) Batch() int { return 50 }
func (r *unblockDeferredPageReader) Read(_ context.Context, subs []*models.Subscription, now time.Time) map[uuid.UUID]*PSPRead {
	out := make(map[uuid.UUID]*PSPRead, len(subs))
	nextBilling := now.Add(20 * 24 * time.Hour)
	started := now.Add(-60 * 24 * time.Hour)
	for _, s := range subs {
		rec := RemoteSubscription{
			RailSubscriptionID: s.RailSubscriptionID,
			Status:             SubscriptionStatusActive,
			PlanID:             "monthly",
			AmountCents:        1000,
			Currency:           "USD",
			IntervalDays:       30,
			StartedAt:          &started,
			NextBillingAt:      &nextBilling,
		}
		out[s.ID] = &PSPRead{
			Terms:                &rec,
			Snapshot:             &RemoteSnapshot{Provider: ProviderNMI, FetchedAt: now, Subscriptions: []RemoteSubscription{rec}},
			TransactionsDeferred: true,
		}
	}
	return out
}
func (r *unblockDeferredPageReader) Verify(_ context.Context, _ []*models.Subscription, _ time.Time) (map[uuid.UUID]*PSPRead, error) {
	return nil, nil
}
func (r *unblockDeferredPageReader) ChargeSchedules(_ context.Context, _ []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func TestEndedPreparatoryReadsDoNotBlockPSPHistoryOrCatchUp(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_unblock")
	ctx := t.Context()
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	bookAsOf := now.Add(-2 * time.Hour)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mid := billing.MerchantID(uuid.New())
	accountID := "gw_unblock_" + mid.UUID().String()[:8]
	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "unblk-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = database.DataPool().Exec(context.Background(), `DELETE FROM billing.psps WHERE merchant_id = $1`, mid.UUID())
		_, _ = database.DataPool().Exec(context.Background(), `DELETE FROM billing.merchants WHERE id = $1`, mid.UUID())
	})

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Unblock History"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "live",
					AccountID:   accountID,
					Secrets:     map[string]string{"security_key": "nmi_sec_unblock"},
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

	pspID := merchants.PspID("nmi", "live", accountID)
	prodID := uuid.New()
	priceID := uuid.New()
	subLiveActive := uuid.New()
	subLivePastDue := uuid.New()
	subEndedImportNoPrice := uuid.New()
	subEndedImportWithRef := uuid.New()
	subEndedResolveSchedule := uuid.New()

	endedDueAt := now.Add(-30 * time.Minute)
	liveDueAt := now.Add(-5 * time.Minute)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)

		started := now.Add(-120 * 24 * time.Hour)
		endedAt := now.Add(-90 * 24 * time.Hour)
		pastDuePeriodEnd := now.Add(-24 * time.Hour)
		insertSub := func(subID uuid.UUID, status string, price *uuid.UUID, railRef *string, dunningState, endReason *string, ended, periodEnd *time.Time, reasons []string, dueAt time.Time) {
			custID := uuid.New()
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, dunning_state, end_reason, started_at, ended_at, current_period_ends_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'nmi', 'nmi_schedule', true, $12, $13)`,
				mid.UUID(), subID, custID, prodID, price, status, dunningState, endReason, started, ended, periodEnd, railRef, pspID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				 VALUES ($1, $2, $3, $4, $5)`,
				mid.UUID(), subID, pspID, reasons, dueAt)
			require.NoError(t, err)
		}

		refLive1 := "nmi_live_active"
		refLive2 := "nmi_live_past_due"
		refEnded1 := "nmi_ended_noprice"
		refEnded2 := "nmi_ended_hist"
		pastDueDunningState := "retrying"
		endedEndReason := "merchant"

		insertSub(subLiveActive, "active", &priceID, &refLive1, nil, nil, nil, nil, []string{PSPReadImport}, liveDueAt)
		insertSub(subLivePastDue, "past_due", &priceID, &refLive2, &pastDueDunningState, nil, nil, &pastDuePeriodEnd, []string{PSPReadImport}, liveDueAt.Add(time.Minute))
		// Ended historical rows with EARLIER due_at than live rows (worst case for ORDER BY due_at).
		insertSub(subEndedImportNoPrice, "ended", nil, &refEnded1, nil, &endedEndReason, &endedAt, nil, []string{PSPReadImport}, endedDueAt)
		insertSub(subEndedImportWithRef, "ended", &priceID, &refEnded2, nil, &endedEndReason, &endedAt, nil, []string{PSPReadImport}, endedDueAt.Add(time.Minute))
		insertSub(subEndedResolveSchedule, "ended", nil, nil, nil, &endedEndReason, &endedAt, nil, []string{PSPReadResolveSchedule}, endedDueAt.Add(2*time.Minute))

		return q.OpenImportedPSPEpisodes(ctx, gen.OpenImportedPSPEpisodesParams{
			MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}, AsOf: bookAsOf,
		})
	})
	require.NoError(t, err)

	fakeReader := &unblockTestReader{
		now:      now,
		liveKeys: []string{"nmi_live_active", "nmi_live_past_due"},
	}
	testRail := &unblockTestRail{reader: fakeReader}
	reg := rails.NewRegistry(testRail)
	verifier := &Verifier{
		DB: database,
		Builder: MerchantFetcherBuilder{
			DB:        database,
			Merchants: svc,
			Rails:     reg,
			Log:       logger,
		},
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
	}

	riverCount := func(kind string) int {
		t.Helper()
		var n int
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.river_job WHERE kind = $1`, kind).Scan(&n))
		return n
	}

	// 1. While live preparatory rows remain, NextPreparatoryPSPReadDue returns
	// the earliest LIVE row's due_at (ignoring earlier ended rows), and CatchUp
	// wakes openrails.psp_reads instead of jumping ahead to openrails.psp_history.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		at, err := database.Gen(ctx).NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{
			MerchantID: mid.UUID(), PspID: pspID,
		})
		require.NoError(t, err)
		require.True(t, at.Equal(liveDueAt), "NextPreparatoryPSPReadDue must select earliest live preparatory row %s, got %s", liveDueAt, at)
		_, _, arming := verifier.Builder.ArmPSP(ctx, mid, pspID)
		require.Equal(t, PSPArmed, arming, "test PSP must be armed")
		_, rows, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, now)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.NotNil(t, rows[0].StaleSince)
		return nil
	}))
	require.NoError(t, verifier.CatchUp(ctx, mid, pspID))
	require.Equal(t, 1, riverCount(jobargs.KindPSPReads), "CatchUp must wake psp_reads while live preparatory reads are due")
	require.Zero(t, riverCount(KindPSPHistory), "CatchUp must not start psp_history while live preparatory reads remain")

	// Clear river_job before testing Phase 1 streaming drain.
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job`)
	require.NoError(t, err)

	// 2. Phase 1 ReadQueued (StreamBootstrap with DeferTransactions=true) settles
	// both live rows and IMMEDIATELY enqueues openrails.psp_history while all 3
	// ended {import}/{resolve_schedule} rows remain queued in billing.psp_reads.
	wait, err := verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)
	require.False(t, testRail.lastBootstrap.Load(), "small import pass (len(full) <= bootstrapRows) must not force Bootstrap")
	require.NotNil(t, wait, "ended rows still queued must keep ReadQueued scheduled to drain them in the background")
	require.Equal(t, pausedEndedReadsSnooze, *wait, "Phase 1 must snooze past due ended rows while Phase 2a hot-window history runs")

	var remainingReads int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID).Scan(&remainingReads))
	require.Equal(t, 3, remainingReads, "the 3 ended rows must remain in psp_reads for background drain")

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		_, err := q.NextPreparatoryPSPReadDue(ctx, gen.NextPreparatoryPSPReadDueParams{MerchantID: mid.UUID(), PspID: pspID})
		require.True(t, errors.Is(err, pgx.ErrNoRows), "ended rows must not satisfy NextPreparatoryPSPReadDue, got err=%v", err)

		hasHot, err := q.HasHotWindowUnsettledSubscriptions(ctx, gen.HasHotWindowUnsettledSubscriptionsParams{MerchantID: mid.UUID(), PspID: pspID})
		require.NoError(t, err)
		require.True(t, hasHot, "deferred live subscriptions must await Phase 2a hot-window history")
		return nil
	}))
	require.Equal(t, 1, riverCount(KindPSPHistory), "ReadQueued must enqueue openrails.psp_history immediately once live preparatory reads finish")
	require.Zero(t, riverCount(KindPSPCatchUp), "ReadQueued must defer CatchUp to Phase 2a hot-window settlement")

	// 2b. While Phase 2a hot-window history has NOT yet crossed HotHistoryWindow,
	// a subsequent ended-only ReadQueued pass must pause ended draining (zero
	// provider Read calls), ensure openrails.psp_history is queued with River
	// uniqueness intact, and snooze so Phase 2a gets 100% of provider pacing.
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job`)
	require.NoError(t, err)
	fakeReader.readCalls.Store(0)

	wait, err = verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)
	require.NotNil(t, wait)
	require.Equal(t, pausedEndedReadsSnooze, *wait, "ended-only ReadQueued must snooze while Phase 2a hot-window history is incomplete")
	require.Zero(t, fakeReader.readCalls.Load(), "ended-only ReadQueued must not probe ended rows while Phase 2a hot-window history is incomplete")
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID).Scan(&remainingReads))
	require.Equal(t, 3, remainingReads, "all 3 ended rows must remain paused in psp_reads until Phase 2a finishes")
	require.Equal(t, 1, riverCount(KindPSPHistory), "paused ended-only ReadQueued must ensure openrails.psp_history is queued")
	var nullUniqueHistory int
	require.NoError(t, database.DataPool().QueryRow(ctx,
		`SELECT count(*) FROM `+schema+`.river_job WHERE kind = $1 AND (unique_key IS NULL OR unique_states IS NULL)`,
		KindPSPHistory).Scan(&nullUniqueHistory))
	require.Zero(t, nullUniqueHistory, "queued openrails.psp_history job must have non-NULL unique_key and unique_states")

	// 3. CatchUp must ALSO enqueue openrails.psp_history (not WakePSPReads or
	// per-subscription Verify) when only ended rows remain in billing.psp_reads
	// and live subscriptions have HasHotWindowUnsettledSubscriptions.
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job`)
	require.NoError(t, err)

	require.NoError(t, verifier.CatchUp(ctx, mid, pspID))
	require.Equal(t, 1, riverCount(KindPSPHistory), "CatchUp must enqueue openrails.psp_history despite queued ended preparatory rows")
	require.Zero(t, riverCount(jobargs.KindPSPReads), "CatchUp must not bounce to WakePSPReads for ended-only preparatory rows")
	require.Zero(t, fakeReader.verifyCalls.Load(), "CatchUp must not fire per-subscription Verify while Phase 2a hot-window history is pending")

	// 4. Phase 2a hot-window completion (tryCompleteHotWindowCatchUp -> completeCatchUp)
	// must close stale_since even while the 3 ended rows still sit in billing.psp_reads,
	// and must wake openrails.psp_reads so paused ended draining resumes cleanly.
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job`)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`UPDATE `+schema+`.subscriptions
		 SET status = 'active', dunning_state = NULL, current_period_starts_at = $2, current_period_ends_at = $3
		 WHERE merchant_id = $1 AND id = ANY($4::uuid[])`,
		mid.UUID(), now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour), []uuid.UUID{subLiveActive, subLivePastDue})
	require.NoError(t, err)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		if err := database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-63 * 24 * time.Hour),
		}); err != nil {
			return err
		}
		if err := verifier.finishHistoryStep(ctx, mid, pspID, ProviderNMI, now, time.Second); err != nil {
			return err
		}
		fresh, rows, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, now)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.True(t, fresh[pspID].Current, "Phase 2a must complete catch-up despite ended rows still in billing.psp_reads")
		require.Nil(t, rows[0].StaleSince)
		require.NotNil(t, rows[0].CaughtUpAt)
		return nil
	}))
	require.Equal(t, 1, riverCount(jobargs.KindPSPReads), "Phase 2a completion must wake paused openrails.psp_reads when ended rows are due")

	// 5. Background ReadQueued passes still drain the 3 ended rows without
	// re-walking the roster or enqueuing redundant history / catch-up jobs.
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job`)
	require.NoError(t, err)
	fakeReader.walkRosterCalls.Store(0)
	fakeReader.readCalls.Store(0)

	wait, err = verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)
	require.False(t, testRail.lastBootstrap.Load(), "post-catch-up small ended pass must not enable Bootstrap")
	require.Nil(t, wait, "all ended rows drained; no further ReadQueued run needed")
	require.Greater(t, fakeReader.readCalls.Load(), int32(0), "ended rows must still drain in the background")

	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID).Scan(&remainingReads))
	require.Zero(t, remainingReads, "all 3 ended rows must be cleared from psp_reads after background drain")
	require.Zero(t, fakeReader.walkRosterCalls.Load(), "ended-only background drain must not re-walk roster after Phase 1 already walked it")
	require.Zero(t, riverCount(KindPSPHistory), "ended-only background drain must not re-queue or wake already-started history")
	require.Zero(t, riverCount(KindPSPCatchUp), "ended-only background drain must not enqueue no-op catch-up once PSP is current")
}

// A failed history read records its failure on psp_sync_state and opens the
// stale episode the overdue detector skips, whatever the failure (#1429).
func TestFailedHistoryReadOpensStaleEpisode(t *testing.T) {
	database, _ := testReconcilePostgresWithRiver(t, "reconcile_hist_fail")
	ctx := t.Context()
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	for _, tc := range []struct {
		name    string
		err     error
		failure PSPFailure
	}{
		{"unavailable", errors.New("nmi query: status 503"), PSPUnreachable},
		{"refused", fmt.Errorf("nmi query: %w", rails.ErrKeyRefused), PSPCredentialsRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mid := billing.MerchantID(uuid.New())
			accountID := "gw_hist_" + mid.UUID().String()[:8]
			_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "hist-"+mid.UUID().String()[:8])
			require.NoError(t, err)
			fs := merchantdocs.NewFileSource()
			fs.Put(mid, merchantdocs.Set{
				HasMerchant: true,
				Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "History Failure"}},
				PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
					"nmi": {Value: merchantdocs.PSP{Rail: "nmi", Environment: "live", AccountID: accountID, Secrets: map[string]string{"security_key": "nmi_sec_hist"}}},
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
			pspID := merchants.PspID("nmi", "live", accountID)

			verifier := &Verifier{
				DB:      database,
				Builder: MerchantFetcherBuilder{DB: database, Merchants: svc, Rails: rails.NewRegistry(&unblockTestRail{historyErr: tc.err}), Log: logger},
				Clock:   clockwork.NewFakeClockAt(now),
				Log:     logger,
			}
			_, err = verifier.ReadHistory(ctx, mid, pspID)
			require.Error(t, err)

			require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
				_, rows, err := PSPFreshness(ctx, database.Gen(ctx), mid.UUID(), &pspID, now)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.NotNil(t, rows[0].Failure, "the failure is recorded")
				require.Equal(t, string(tc.failure), *rows[0].Failure)
				require.NotNil(t, rows[0].StaleSince, "the failed read opens a stale episode")
				return nil
			}))
		})
	}
}

type strandedFutureCancelCCBillRail struct {
	prober SubscriptionProber
}

func (r *strandedFutureCancelCCBillRail) ID() models.Rail { return models.RailCCBill }
func (r *strandedFutureCancelCCBillRail) Descriptor() rails.Descriptor {
	d, _ := rails.Lookup(models.RailCCBill)
	return d
}
func (r *strandedFutureCancelCCBillRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ ArmOptions) ArmedRail {
	return ArmedRail{Prober: r.prober}
}
func (r *strandedFutureCancelCCBillRail) StepHistory(_ context.Context, _ HistoryStepRequest) (time.Duration, error) {
	return 0, nil
}

func TestStrandedUnreadFutureCancelLiveSubAutoEnqueuedAndCompletesHotWindowCatchUp(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_stranded_cap")
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	bookAsOf := now.Add(-2 * time.Hour)
	futureEnd := now.Add(14 * 24 * time.Hour)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mid := billing.MerchantID(uuid.New())
	accountID := "945280"
	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "strand-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = database.DataPool().Exec(context.Background(), `DELETE FROM billing.psps WHERE merchant_id = $1`, mid.UUID())
		_, _ = database.DataPool().Exec(context.Background(), `DELETE FROM billing.merchants WHERE id = $1`, mid.UUID())
	})

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Stranded Future Cancel"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"ccbill": {
				Value: merchantdocs.PSP{
					Rail:        "ccbill",
					Environment: "live",
					AccountID:   accountID,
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

	pspID := merchants.PspID("ccbill", "live", accountID)
	prodID, custID, subID, impID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	mctx := merchant.WithID(ctx, mid)

	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		// Exact migration-normalized shape: active + cancel_at_period_end=true, future current_period_ends_at,
		// provider_read_at IS NULL, import_records.state='awaiting_read', and ZERO rows in billing.psp_reads.
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, status, cancel_at_period_end, end_reason, canceled_at, started_at, current_period_starts_at, current_period_ends_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id, provider_read_at)
			 VALUES ($1, $2, $3, $4, 'active', true, 'user', $5, $6, $7, $8, 'ccbill', 'provider', false, '0551234', $9, NULL)`,
			mid.UUID(), subID, custID, prodID, now.Add(-24*time.Hour), now.Add(-45*24*time.Hour), now.Add(-16*24*time.Hour), futureEnd, pspID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
			 VALUES ($1, $2, 'book', 'landed', $3, 1, 0, 0, 0)`,
			mid.UUID(), impID, bookAsOf)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.import_records (merchant_id, import_id, psp_id, kind, source_id, object_id, customer_id, state)
			 VALUES ($1, $2, $3, 'subscription', 'cc-cap-1', $4, $5, 'awaiting_read')`,
			mid.UUID(), impID, pspID, subID, custID)
		require.NoError(t, err)
		if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-40 * 24 * time.Hour),
		}); err != nil {
			return err
		}
		return q.OpenImportedPSPEpisodes(ctx, gen.OpenImportedPSPEpisodesParams{
			MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}, AsOf: bookAsOf,
		})
	})
	require.NoError(t, err)

	prober := &seqProber{fn: func(_ int, subj ProbeSubject) (*RemoteSnapshot, error) {
		return &RemoteSnapshot{
			Provider:  ProviderCCBill,
			FetchedAt: now,
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: subj.RailSubscriptionID,
				Status:             SubscriptionStatusCanceled,
				RawStatus:          "0",
				NextBillingAt:      &futureEnd,
			}},
		}, nil
	}}
	verifier := &Verifier{
		DB: database,
		Builder: MerchantFetcherBuilder{
			DB:        database,
			Merchants: svc,
			Rails:     rails.NewRegistry(&strandedFutureCancelCCBillRail{prober: prober}),
			Log:       logger,
		},
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
	}

	// 1. Hot-window finish detects the stranded unread live sub, enqueues it into
	// billing.psp_reads, wakes openrails.psp_reads, and keeps stale_since open until read.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		prog, err := q.LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}})
		require.NoError(t, err)
		require.Equal(t, int64(1), prog[0].Waiting)
		require.Equal(t, int64(0), prog[0].Queued)

		require.NoError(t, verifier.finishHistoryStep(ctx, mid, pspID, ProviderCCBill, now, time.Second))

		prog, err = q.LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}})
		require.NoError(t, err)
		require.Equal(t, int64(1), prog[0].Queued, "stranded unread live subscription must be auto-enqueued into billing.psp_reads")

		_, rows, err := PSPFreshness(ctx, q, mid.UUID(), &pspID, now)
		require.NoError(t, err)
		require.NotNil(t, rows[0].StaleSince, "stale_since must stay open until the auto-enqueued live sub is read")
		return nil
	}))
	var readJobs int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.river_job WHERE kind = $1`, jobargs.KindPSPReads).Scan(&readJobs))
	require.Equal(t, 1, readJobs, "auto-enqueue must wake openrails.psp_reads")

	// 2. ReadQueued reads the auto-enqueued subscription, setting provider_read_at and settling import_records.
	wait, err := verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)
	require.Nil(t, wait)

	// 3. Next hot-window check sees HasUnreadLiveSubscriptions=false, clears stale_since, and PSPFreshness becomes Current=true.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		unread, err := q.HasUnreadLiveSubscriptions(ctx, gen.HasUnreadLiveSubscriptionsParams{MerchantID: mid.UUID(), PspID: pspID})
		require.NoError(t, err)
		require.False(t, unread)

		require.NoError(t, verifier.finishHistoryStep(ctx, mid, pspID, ProviderCCBill, now, time.Second))

		prog, err := q.LiveProviderReadProgress(ctx, gen.LiveProviderReadProgressParams{MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}})
		require.NoError(t, err)
		require.Equal(t, int64(0), prog[0].Waiting)
		require.Equal(t, int64(0), prog[0].Queued)

		fresh, rows, err := PSPFreshness(ctx, q, mid.UUID(), &pspID, now)
		require.NoError(t, err)
		require.True(t, fresh[pspID].Current, "PSPFreshness must report Current=true once stranded future-cancel sub is read and hot-window catch-up completes")
		require.Nil(t, rows[0].StaleSince)
		require.NotNil(t, rows[0].CaughtUpAt)
		return nil
	}))
}

// TestMixedBatchLiveMismatchesTriggerPhase2aWithoutProbingEndedRows proves that
// when a ReadQueued pass sees a mixed batch of live mismatch rows (absent from
// the provider's live roster, requiring per-row Read probes) followed by
// historical ended import rows with earlier due_at, ReadQueued probes ONLY the
// live rows, skips all ended rows, immediately queues openrails.psp_history,
// and snoozes until Phase 2a finishes.
func TestMixedBatchLiveMismatchesTriggerPhase2aWithoutProbingEndedRows(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_mixed_defer")
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	bookAsOf := now.Add(-2 * time.Hour)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mid := billing.MerchantID(uuid.New())
	accountID := "gw_mixed_" + mid.UUID().String()[:8]
	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mixed-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = database.DataPool().Exec(context.Background(), `DELETE FROM billing.psps WHERE merchant_id = $1`, mid.UUID())
		_, _ = database.DataPool().Exec(context.Background(), `DELETE FROM billing.merchants WHERE id = $1`, mid.UUID())
	})

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "Mixed Defer"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "live",
					AccountID:   accountID,
					Secrets:     map[string]string{"security_key": "nmi_sec_mixed"},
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

	pspID := merchants.PspID("nmi", "live", accountID)
	prodID := uuid.New()
	priceID := uuid.New()
	endedDueAt := now.Add(-30 * time.Minute)
	liveDueAt := now.Add(-5 * time.Minute)
	started := now.Add(-120 * 24 * time.Hour)
	endedAt := now.Add(-90 * 24 * time.Hour)
	endedReason := "merchant"

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)

		insertSub := func(status string, price *uuid.UUID, railRef string, endReason *string, ended *time.Time, dueAt time.Time) {
			subID := uuid.New()
			custID := uuid.New()
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, end_reason, started_at, ended_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'nmi', 'nmi_schedule', true, $10, $11)`,
				mid.UUID(), subID, custID, prodID, price, status, endReason, started, ended, railRef, pspID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				 VALUES ($1, $2, $3, $4, $5)`,
				mid.UUID(), subID, pspID, []string{PSPReadImport}, dueAt)
			require.NoError(t, err)
		}

		// 3 live mismatch rows absent from the live roster (must be probed via Read).
		for i := range 3 {
			insertSub("active", &priceID, fmt.Sprintf("nmi_live_mismatch_%d", i), nil, nil, liveDueAt.Add(time.Duration(i)*time.Second))
		}
		// 5 historical ended rows with price_id IS NULL and earlier due_at.
		for i := range 5 {
			insertSub("ended", nil, fmt.Sprintf("nmi_hist_ended_%d", i), &endedReason, &endedAt, endedDueAt.Add(time.Duration(i)*time.Second))
		}
		return q.OpenImportedPSPEpisodes(ctx, gen.OpenImportedPSPEpisodesParams{
			MerchantID: mid.UUID(), PspIds: []uuid.UUID{pspID}, AsOf: bookAsOf,
		})
	})
	require.NoError(t, err)

	// Simulate post-StreamBootstrap run (warm cache already streamed; StreamBootstrap
	// returns Handled=false so the remaining live mismatches go through reader.Read
	// and receive deletion tombstones settling them to ended).
	fakeReader := &unblockTestReader{now: now, tombstoneLive: true}
	fakeReader.streamOnce.Store(true)
	testRail := &unblockTestRail{reader: fakeReader}
	verifier := &Verifier{
		DB: database,
		Builder: MerchantFetcherBuilder{
			DB:        database,
			Merchants: svc,
			Rails:     rails.NewRegistry(testRail),
			Log:       logger,
		},
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
	}

	riverCount := func(kind string) int {
		t.Helper()
		var n int
		require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.river_job WHERE kind = $1`, kind).Scan(&n))
		return n
	}

	wait, err := verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)
	require.NotNil(t, wait)
	require.Equal(t, pausedEndedReadsSnooze, *wait, "mixed batch must snooze past trailing ended rows once live mismatches finish")
	require.Equal(t, int32(3), fakeReader.readCalls.Load(), "mixed batch must probe ONLY the 3 live mismatch rows and zero of the 5 historical ended rows")

	var remainingReads int
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID).Scan(&remainingReads))
	require.Equal(t, 5, remainingReads, "all 5 historical ended rows must stay paused in psp_reads for post-Phase-2a background drain")
	require.Equal(t, 1, riverCount(KindPSPHistory), "Phase 2a psp_history must be queued immediately once the 3 live mismatch rows drain")

	// Once Phase 2a finishes (caught_up_at set), background ReadQueued drains all 5 ended rows cleanly.
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job`)
	require.NoError(t, err)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		if err := database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-60 * 24 * time.Hour),
		}); err != nil {
			return err
		}
		return verifier.finishHistoryStep(ctx, mid, pspID, ProviderNMI, now, time.Second)
	}))

	fakeReader.readCalls.Store(0)
	wait, err = verifier.ReadQueued(ctx, mid, pspID)
	require.NoError(t, err)
	require.Nil(t, wait)
	require.Equal(t, int32(5), fakeReader.readCalls.Load(), "post-Phase-2a background drain must read all 5 ended rows")
	require.NoError(t, database.DataPool().QueryRow(ctx, `SELECT count(*) FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID).Scan(&remainingReads))
	require.Zero(t, remainingReads)
}
