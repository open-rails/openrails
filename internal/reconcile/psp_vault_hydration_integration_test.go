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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/rails"
)

type stubVaultHydrationRail struct {
	rails.StaticRail
	historySteps   atomic.Int32
	hydrationSteps atomic.Int32
	cursorTarget   func(step int32) (time.Time, time.Duration)
	hydrationErr   error
}

func (r *stubVaultHydrationRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ ArmOptions) ArmedRail {
	return ArmedRail{Prober: stubNoopProber{}}
}

func (r *stubVaultHydrationRail) StepHistory(ctx context.Context, req HistoryStepRequest) (time.Duration, error) {
	n := r.historySteps.Add(1)
	at, wait := r.cursorTarget(n)
	if err := req.DB.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
		MerchantID: req.MerchantID, PspID: req.PSPID, EventDomain: HistoryCursor, WatermarkAt: at,
	}); err != nil {
		return 0, err
	}
	return wait, nil
}

func (r *stubVaultHydrationRail) StepVaultHydration(_ context.Context, _ VaultHydrationRequest) (VaultHydrationResult, error) {
	r.hydrationSteps.Add(1)
	if r.hydrationErr != nil {
		return VaultHydrationResult{}, r.hydrationErr
	}
	return VaultHydrationResult{Pages: 1, VaultsSeen: 5}, nil
}

type stubNoopProber struct{}

func (stubNoopProber) ProbeSubscription(context.Context, ProbeSubject) (*RemoteSnapshot, error) {
	return &RemoteSnapshot{}, nil
}

func TestReadHistoryQueuesVaultHydrationOnceAtHotBoundaryAndSkipsArchivedPSP(t *testing.T) {
	database, schema := testReconcilePostgresWithRiver(t, "reconcile_vhydr")
	ctx := t.Context()
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)

	mid := billing.MerchantID(uuid.New())
	pspActive := uuid.New()
	pspArchived := uuid.New()

	_, err := database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "vhydr-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspActive, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "test", AccountID: "acc-live",
		}); err != nil {
			return err
		}
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspArchived, MerchantID: mid.UUID(), Key: "nmi-arch", Rail: "nmi", Environment: "test", AccountID: "acc-arch",
		})
		return err
	}))

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	src := merchantdocs.NewFileSource()
	src.Put(mid, merchantdocs.Set{
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi-live": {
				Revision: 1,
				Value: merchantdocs.PSP{
					Rail: "nmi", Environment: "test", AccountID: "acc-live", Archived: false,
				},
			},
			"nmi-arch": {
				Revision: 1,
				Value: merchantdocs.PSP{
					Rail: "nmi", Environment: "test", AccountID: "acc-arch", Archived: true,
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, src)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)

	hotCutoff := now.Add(-HotHistoryWindow)
	stub := &stubVaultHydrationRail{
		StaticRail: rails.StaticRailFor(models.RailNMI),
		cursorTarget: func(step int32) (time.Time, time.Duration) {
			switch step {
			case 1:
				// Still inside hot window (now - 30d): must NOT queue hydration yet.
				return now.Add(-30 * 24 * time.Hour), time.Second
			case 2:
				// Crosses hot window right at hotCutoff: MUST queue hydration once!
				return hotCutoff, time.Second
			default:
				// Phase 2b deeper backfill (already past hotCutoff): must NOT re-queue!
				return hotCutoff.Add(-30 * 24 * time.Hour), time.Second
			}
		},
	}
	reg := rails.NewRegistry(stub)

	v := &Verifier{
		DB:    database,
		Clock: clockwork.NewFakeClockAt(now),
		Log:   logger,
		Builder: MerchantFetcherBuilder{
			Rails:     reg,
			Merchants: merchSvc,
			DB:        database,
			Log:       logger,
		},
	}
	v.init()

	countHydrationJobs := func(psp uuid.UUID) int {
		t.Helper()
		var n int
		require.NoError(t, database.DataPool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.river_job WHERE kind = $1 AND args->>'psp_id' = $2`,
			KindPSPVaultHydration, psp.String()).Scan(&n))
		return n
	}

	// Step 1: inside hot window -> 0 hydration jobs queued, durable state remains NULL.
	_, err = v.ReadHistory(ctx, mid, pspActive)
	require.NoError(t, err)
	require.Equal(t, 0, countHydrationJobs(pspActive), "must not queue vault hydration before hot window completes")

	// Step 2: crosses hotCutoff -> 1 hydration job queued and durable state = VaultHydrationQueued (1)!
	_, err = v.ReadHistory(ctx, mid, pspActive)
	require.NoError(t, err)
	require.Equal(t, 1, countHydrationJobs(pspActive), "must queue background vault hydration once when hot window completes")
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		incomplete, err := jobargs.IncompleteVaultHydration(ctx, database.Gen(ctx), mid.UUID(), pspActive)
		require.NoError(t, err)
		require.True(t, incomplete, "queued vault hydration must be durably marked incomplete until finished")
		return nil
	}))

	// Delete the queued job to prove Step 3 (Phase 2b) does NOT re-queue it (durable mark=1 blocks re-queue)!
	_, err = database.DataPool().Exec(ctx, `DELETE FROM `+schema+`.river_job WHERE kind = $1`, KindPSPVaultHydration)
	require.NoError(t, err)

	// Step 3: Phase 2b -> durable state=1 prevents duplicate re-queue!
	_, err = v.ReadHistory(ctx, mid, pspActive)
	require.NoError(t, err)
	require.Equal(t, 0, countHydrationJobs(pspActive), "Phase 2b steps must not re-queue vault hydration")

	// Advisory mode credentials refusal must NOT record failure or stale state on psp_sync_state!
	stub.hydrationErr = rails.ErrKeyRefused
	_, _, err = v.StepVaultHydration(ctx, mid, pspActive, "", true)
	require.ErrorIs(t, err, rails.ErrKeyRefused)
	var syncFailure *string
	var syncFailedAt, syncStaleSince *time.Time
	var syncHydrationState *string
	err = database.DataPool().QueryRow(ctx,
		`SELECT failure, failed_at, stale_since, vault_hydration_state FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
		mid.UUID(), pspActive).Scan(&syncFailure, &syncFailedAt, &syncStaleSince, &syncHydrationState)
	require.NoError(t, err)
	require.Nil(t, syncFailure, "advisory mode must never record failure on psp_sync_state")
	require.Nil(t, syncFailedAt, "advisory mode must never record failed_at on psp_sync_state")
	require.Nil(t, syncStaleSince, "advisory mode must never open stale_since on psp_sync_state")
	require.NotNil(t, syncHydrationState)
	require.Equal(t, jobargs.VaultHydrationQueued, *syncHydrationState)
	stub.hydrationErr = nil

	// StepVaultHydration on active PSP executes the rail provider and stamps durable state = VaultHydrationDone (2).
	res, wait, err := v.StepVaultHydration(ctx, mid, pspActive, "", false)
	require.NoError(t, err)
	require.Zero(t, wait)
	require.Equal(t, 1, res.Pages)
	require.Equal(t, int32(2), stub.hydrationSteps.Load())
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		incomplete, err := jobargs.IncompleteVaultHydration(ctx, database.Gen(ctx), mid.UUID(), pspActive)
		require.NoError(t, err)
		require.False(t, incomplete, "completed vault hydration must clear incomplete state")
		return nil
	}))

	// StepVaultHydration on ARCHIVED PSP hits PSPDisabled and skips completely with ZERO provider calls!
	archRes, archWait, err := v.StepVaultHydration(ctx, mid, pspArchived, "", false)
	require.NoError(t, err)
	require.Zero(t, archWait)
	require.Zero(t, archRes)
	require.Equal(t, int32(2), stub.hydrationSteps.Load(), "archived PSP must never invoke StepVaultHydration")

	// ReadHistory crossing hotCutoff on ARCHIVED PSP must NOT queue vault hydration!
	stub.cursorTarget = func(int32) (time.Time, time.Duration) { return hotCutoff, time.Second }
	_, err = v.ReadHistory(ctx, mid, pspArchived)
	require.NoError(t, err)
	require.Equal(t, 0, countHydrationJobs(pspArchived), "archived PSP must never queue background vault hydration")
}
